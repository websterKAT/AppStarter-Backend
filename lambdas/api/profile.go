package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"appstarter/api/middleware"
)

// The onboarding wizard saves one step at a time, so initializationStep records the last
// step the user finished. It lets the client resume where it left off, and it is what
// accessOnboarding reads to decide whether the wizard's routes are still free.
//
// To add a step: give it the next number, move stepCompleted to it, and make its handler
// raise the step with raiseStep (never set it lower than it already is).
const (
	stepProfile     = 1
	stepPreferences = 2
	stepCompleted   = stepPreferences
)

const (
	maxDisplayNameLen = 60
	maxGoalLen        = 200
)

// Profile is the PROFILE item as stored in DynamoDB. Attribute names are camelCase and
// match docs/DATA_MODEL.md; the same shape is returned to the client.
type Profile struct {
	PK                 string `json:"-" dynamodbav:"PK"`
	SK                 string `json:"-" dynamodbav:"SK"`
	EntityType         string `json:"entityType" dynamodbav:"entityType"`
	Email              string `json:"email" dynamodbav:"email"`
	DisplayName        string `json:"displayName" dynamodbav:"displayName"`
	Goal               string `json:"goal" dynamodbav:"goal"`
	InitializationStep int    `json:"initializationStep" dynamodbav:"initializationStep"`
	CreatedAt          string `json:"createdAt" dynamodbav:"createdAt"`
	UpdatedAt          string `json:"updatedAt" dynamodbav:"updatedAt"`
	IsActive           bool   `json:"isActive" dynamodbav:"isActive"`
	Version            int    `json:"version" dynamodbav:"version"`
}

// Request bodies use pointers so a missing field is distinguishable from an empty one.
type createProfileRequest struct {
	DisplayName *string `json:"displayName"`
}

type updateProfileRequest struct {
	DisplayName *string `json:"displayName"`
}

type updatePreferencesRequest struct {
	Goal *string `json:"goal"`
}

// handleGetMe is the session bootstrap: it answers both of the questions the client has
// to resolve before it can show anything — how far through onboarding the user got, and
// whether their subscription entitles them to the app at all.
//
// Both travel together so a cold start costs one round trip rather than two, and so the
// client can never render a screen based on one of them while the other is still in
// flight.
func handleGetMe(ctx context.Context, rc requestContext) (int, interface{}, error) {
	profile, err := getProfile(ctx, rc.UID)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("get profile: %w", err))
	}

	step := 0
	if profile != nil {
		step = profile.InitializationStep
	}

	now := time.Now()

	subscription, err := getSubscription(ctx, rc.UID)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("get subscription: %w", err))
	}

	complimentary, err := complimentaryAccess(ctx, rc.UID, subscription, now)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("get complimentary: %w", err))
	}

	body := map[string]interface{}{
		"uid":                rc.UID,
		"email":              rc.Email,
		"initialized":        step >= stepCompleted,
		"initializationStep": step,
		"profile":            profile,
		"subscription":       subscriptionView(subscription, complimentary, now),
	}
	return http.StatusOK, body, nil
}

// handleCreateProfile saves step 1 of onboarding. Re-submitting the step is allowed — the
// user can walk back through the wizard — until onboarding is finished, after which it
// is a 409 and PATCH /profile is the way to edit.
func handleCreateProfile(ctx context.Context, rc requestContext) (int, interface{}, error) {
	var request createProfileRequest
	if err := json.Unmarshal([]byte(rc.Body), &request); err != nil {
		return 0, nil, middleware.BadRequest("invalid request body")
	}
	if request.DisplayName == nil {
		return 0, nil, middleware.BadRequest("displayName is required")
	}
	displayName, err := validateDisplayName(*request.DisplayName)
	if err != nil {
		return 0, nil, err
	}

	now := nowStamp()
	profile := Profile{
		PK:                 userPK(rc.UID),
		SK:                 profileSK,
		EntityType:         "profile",
		Email:              rc.Email,
		DisplayName:        displayName,
		InitializationStep: stepProfile,
		CreatedAt:          now,
		UpdatedAt:          now,
		IsActive:           true,
		Version:            1,
	}

	item, err := attributevalue.MarshalMap(profile)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("marshal profile: %w", err))
	}

	// A transaction of one, so this is the place to add the writes that should land with
	// the profile (seed data, default settings) and have them all succeed or none. Keep
	// the profile first: a condition failure at index 0 then always means "it exists".
	_, err = db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{{
			Put: &types.Put{
				TableName:           aws.String(tableName),
				Item:                item,
				ConditionExpression: aws.String("attribute_not_exists(PK)"),
			},
		}},
	})
	if err != nil {
		// The profile is already there: the user came back to this step, so update it.
		if conditionFailedAt(err, 0) {
			return updateUnfinishedProfile(ctx, rc.UID, displayName)
		}
		return 0, nil, middleware.Internal(fmt.Errorf("put profile: %w", err))
	}

	return http.StatusCreated, map[string]interface{}{"profile": profile}, nil
}

// updateUnfinishedProfile rewrites the step 1 answers on an existing profile. It refuses
// once onboarding is complete: editing a finished profile is PATCH /profile, which sits
// behind the subscription.
func updateUnfinishedProfile(ctx context.Context, uid, displayName string) (int, interface{}, error) {
	_, err := db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{{
			Update: &types.Update{
				TableName: aws.String(tableName),
				Key:       profileKey(uid),
				UpdateExpression: aws.String(
					"SET #displayName = :displayName, #updatedAt = :now, #version = #version + :one"),
				ConditionExpression: aws.String("attribute_exists(PK) AND #step < :completed"),
				ExpressionAttributeNames: map[string]string{
					"#displayName": "displayName",
					"#step":        "initializationStep",
					"#updatedAt":   "updatedAt",
					"#version":     "version",
				},
				ExpressionAttributeValues: map[string]types.AttributeValue{
					":displayName": &types.AttributeValueMemberS{Value: displayName},
					":completed":   numberValue(stepCompleted),
					":now":         &types.AttributeValueMemberS{Value: nowStamp()},
					":one":         numberValue(1),
				},
			},
		}},
	})
	if err != nil {
		if conditionFailedAt(err, -1) {
			return 0, nil, middleware.Conflict("profile already initialized")
		}
		return 0, nil, middleware.Internal(fmt.Errorf("update profile: %w", err))
	}

	return profileResponse(ctx, uid)
}

// handleUpdateProfile is the settings-screen edit. Unlike POST /profile it stays
// available after onboarding — and, being paid, only to a live subscriber.
func handleUpdateProfile(ctx context.Context, rc requestContext) (int, interface{}, error) {
	var request updateProfileRequest
	if err := json.Unmarshal([]byte(rc.Body), &request); err != nil {
		return 0, nil, middleware.BadRequest("invalid request body")
	}
	if request.DisplayName == nil {
		return 0, nil, middleware.BadRequest("provide displayName")
	}
	displayName, err := validateDisplayName(*request.DisplayName)
	if err != nil {
		return 0, nil, err
	}

	err = updateProfileFields(ctx, rc.UID, map[string]types.AttributeValue{
		"displayName": &types.AttributeValueMemberS{Value: displayName},
	})
	if err != nil {
		return 0, nil, err
	}
	return profileResponse(ctx, rc.UID)
}

// handleUpdatePreferences saves the last onboarding step, which finishes onboarding. It
// is also how the same fields are edited afterwards, which is why it is an onboarding
// route rather than a one-off: free during the wizard, paid once it is done.
func handleUpdatePreferences(ctx context.Context, rc requestContext) (int, interface{}, error) {
	var request updatePreferencesRequest
	if err := json.Unmarshal([]byte(rc.Body), &request); err != nil {
		return 0, nil, middleware.BadRequest("invalid request body")
	}
	if request.Goal == nil {
		return 0, nil, middleware.BadRequest("goal is required")
	}
	goal := strings.TrimSpace(*request.Goal)
	if utf8.RuneCountInString(goal) > maxGoalLen {
		return 0, nil, middleware.BadRequest(fmt.Sprintf("goal must be at most %d characters", maxGoalLen))
	}

	profile, err := getProfile(ctx, rc.UID)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("get profile: %w", err))
	}
	if profile == nil {
		return 0, nil, middleware.NotFoundMessage("profile not initialized")
	}

	err = updateProfileFields(ctx, rc.UID, map[string]types.AttributeValue{
		"goal":               &types.AttributeValueMemberS{Value: goal},
		"initializationStep": numberValue(raiseStep(profile.InitializationStep, stepPreferences)),
	})
	if err != nil {
		return 0, nil, err
	}
	return profileResponse(ctx, rc.UID)
}

// raiseStep never moves a user backwards: re-saving an earlier step from settings must
// not reopen a wizard they already finished.
func raiseStep(current, reached int) int {
	if current > reached {
		return current
	}
	return reached
}

// updateProfileFields sets the given attributes on an existing profile and bumps its
// audit fields. Attribute names come from this file, never from the request, so they are
// safe to put into the expression.
func updateProfileFields(ctx context.Context, uid string, fields map[string]types.AttributeValue) error {
	assignments := []string{"#updatedAt = :now", "#version = #version + :one"}
	names := map[string]string{"#updatedAt": "updatedAt", "#version": "version"}
	values := map[string]types.AttributeValue{
		":now": &types.AttributeValueMemberS{Value: nowStamp()},
		":one": numberValue(1),
	}
	for name, value := range fields {
		assignments = append(assignments, "#"+name+" = :"+name)
		names["#"+name] = name
		values[":"+name] = value
	}

	_, err := db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{{
			Update: &types.Update{
				TableName:                 aws.String(tableName),
				Key:                       profileKey(uid),
				UpdateExpression:          aws.String("SET " + strings.Join(assignments, ", ")),
				ConditionExpression:       aws.String("attribute_exists(PK)"),
				ExpressionAttributeNames:  names,
				ExpressionAttributeValues: values,
			},
		}},
	})
	if err != nil {
		if conditionFailedAt(err, -1) {
			return middleware.NotFoundMessage("profile not initialized")
		}
		return middleware.Internal(fmt.Errorf("update profile: %w", err))
	}
	return nil
}

// profileResponse re-reads the profile after a write. TransactWriteItems returns no
// attributes, and one extra GetItem is cheaper than keeping a second copy of the update
// logic in Go to predict the result.
func profileResponse(ctx context.Context, uid string) (int, interface{}, error) {
	profile, err := getProfile(ctx, uid)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("get profile: %w", err))
	}
	if profile == nil {
		return 0, nil, middleware.NotFoundMessage("profile not initialized")
	}
	return http.StatusOK, map[string]interface{}{"profile": profile}, nil
}

func validateDisplayName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", middleware.BadRequest("displayName must not be empty")
	}
	if utf8.RuneCountInString(name) > maxDisplayNameLen {
		return "", middleware.BadRequest(fmt.Sprintf("displayName must be at most %d characters", maxDisplayNameLen))
	}
	return name, nil
}

// getProfile returns nil (with no error) when the user has no PROFILE item yet.
func getProfile(ctx context.Context, uid string) (*Profile, error) {
	output, err := db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(tableName),
		Key:       profileKey(uid),
	})
	if err != nil {
		return nil, err
	}
	if output.Item == nil {
		return nil, nil
	}

	var profile Profile
	if err := attributevalue.UnmarshalMap(output.Item, &profile); err != nil {
		return nil, err
	}
	if !profile.IsActive {
		return nil, nil
	}

	return &profile, nil
}

// deleteAuthUser is indirected through a variable so handler tests can run without a
// Firebase service account, the same way db is swapped for a fake.
var deleteAuthUser = middleware.DeleteUser

// Account deletion is irreversible and has no soft-delete to walk back from, so the
// client has to say so explicitly. It stops a mis-wired client wiping an account with a
// bare DELETE it issued by accident.
const deleteAccountConfirmation = "DELETE"

type deleteAccountRequest struct {
	Confirm string `json:"confirm"`
}

// handleDeleteAccount erases the account: first every item the user owns, then the
// Firebase identity that reaches them.
//
// The order is not interchangeable. Deleting the identity first would, if the data
// delete then failed, leave the user unable to sign in and retry while their data stayed
// in the table with no one able to reach it — the exact outcome the deletion is meant to
// prevent. Data first fails the other way instead: records gone, sign-in briefly still
// live, which the client resolves by calling this again.
//
// If you add storage outside DynamoDB (S3 uploads, a search index), delete it here too,
// between the data and the identity.
func handleDeleteAccount(ctx context.Context, rc requestContext) (int, interface{}, error) {
	var request deleteAccountRequest
	if strings.TrimSpace(rc.Body) != "" {
		if err := json.Unmarshal([]byte(rc.Body), &request); err != nil {
			return 0, nil, middleware.BadRequest("invalid request body")
		}
	}
	if request.Confirm != deleteAccountConfirmation {
		return 0, nil, middleware.BadRequest(
			`confirm must be "` + deleteAccountConfirmation + `" to delete the account`)
	}

	deleted, err := deleteUserData(ctx, rc.UID)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("delete user data (%d items removed): %w", deleted, err))
	}

	if err := deleteAuthUser(ctx, rc.UID); err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("delete auth identity: %w", err))
	}

	return http.StatusOK, map[string]interface{}{
		"deleted":      true,
		"itemsDeleted": deleted,
	}, nil
}
