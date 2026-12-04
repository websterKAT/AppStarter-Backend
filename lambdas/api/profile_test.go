package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"appstarter/api/middleware"
)

// confirmedDeleteBody is the body a client must send to erase an account.
const confirmedDeleteBody = `{"confirm":"DELETE"}`

// profileStore fakes a table holding at most one PROFILE item, applying the profile
// handlers' writes to it closely enough to check what they stored.
type profileStore struct {
	profile *Profile
}

func (s *profileStore) fake(t *testing.T) *fakeDynamo {
	t.Helper()

	return &fakeDynamo{
		getItemFunc: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if input.Key["SK"].(*types.AttributeValueMemberS).Value != profileSK || s.profile == nil {
				return &dynamodb.GetItemOutput{}, nil
			}
			return &dynamodb.GetItemOutput{Item: mustMarshal(t, *s.profile)}, nil
		},
		transactFunc: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			write := input.TransactItems[0]
			switch {
			case write.Put != nil:
				if s.profile != nil {
					return nil, conditionFailed()
				}
				var stored Profile
				if err := attributevalue.UnmarshalMap(write.Put.Item, &stored); err != nil {
					t.Fatalf("unmarshal put: %v", err)
				}
				s.profile = &stored
			case write.Update != nil:
				if s.profile == nil {
					return nil, conditionFailed()
				}
				condition := *write.Update.ConditionExpression
				if strings.Contains(condition, "< :completed") && s.profile.InitializationStep >= stepCompleted {
					return nil, conditionFailed()
				}
				applyProfileUpdate(s.profile, write.Update)
			}
			return &dynamodb.TransactWriteItemsOutput{}, nil
		},
	}
}

// applyProfileUpdate interprets the "SET #name = :name" assignments the handlers build.
func applyProfileUpdate(profile *Profile, update *types.Update) {
	values := update.ExpressionAttributeValues
	for _, attribute := range update.ExpressionAttributeNames {
		value, ok := values[":"+attribute]
		if !ok {
			continue
		}
		switch attribute {
		case "displayName":
			profile.DisplayName = value.(*types.AttributeValueMemberS).Value
		case "goal":
			profile.Goal = value.(*types.AttributeValueMemberS).Value
		case "initializationStep":
			step, _ := strconv.Atoi(value.(*types.AttributeValueMemberN).Value)
			profile.InitializationStep = step
		}
	}
	profile.Version++
}

// conditionFailed is what DynamoDB returns when a transaction's only write fails its
// condition.
func conditionFailed() error {
	code := "ConditionalCheckFailed"
	return &types.TransactionCanceledException{
		CancellationReasons: []types.CancellationReason{{Code: &code}},
	}
}

func profileAt(step int) *Profile {
	return &Profile{
		PK: userPK("uid-1"), SK: profileSK, EntityType: "profile",
		DisplayName: "Ada", InitializationStep: step, IsActive: true, Version: 1,
	}
}

// ---------------------------------------------------------------------------
// POST /profile
// ---------------------------------------------------------------------------

func TestCreateProfileStartsOnboarding(t *testing.T) {
	store := &profileStore{}
	useFakeDB(t, store.fake(t))

	status, body, err := handleCreateProfile(context.Background(), requestContext{
		UID: "uid-1", Email: "ada@example.com", Body: `{"displayName":"  Ada  "}`,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusCreated {
		t.Errorf("status = %d, want %d", status, http.StatusCreated)
	}

	profile := body.(map[string]interface{})["profile"].(Profile)
	if profile.DisplayName != "Ada" {
		t.Errorf("displayName = %q, want it trimmed to Ada", profile.DisplayName)
	}
	if profile.InitializationStep != stepProfile {
		t.Errorf("step = %d, want %d", profile.InitializationStep, stepProfile)
	}
	if store.profile == nil || store.profile.Email != "ada@example.com" {
		t.Error("the profile was not stored with the caller's email")
	}
}

// The user can walk back to step 1 while the wizard is unfinished.
func TestCreateProfileUpdatesWhenRevisited(t *testing.T) {
	store := &profileStore{profile: profileAt(stepProfile)}
	useFakeDB(t, store.fake(t))

	status, body, err := handleCreateProfile(context.Background(), requestContext{
		UID: "uid-1", Body: `{"displayName":"Grace"}`,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want %d", status, http.StatusOK)
	}
	if got := body.(map[string]interface{})["profile"].(*Profile).DisplayName; got != "Grace" {
		t.Errorf("displayName = %q, want Grace", got)
	}
}

func TestCreateProfileRejectsAfterOnboarding(t *testing.T) {
	store := &profileStore{profile: profileAt(stepCompleted)}
	useFakeDB(t, store.fake(t))

	_, _, err := handleCreateProfile(context.Background(), requestContext{
		UID: "uid-1", Body: `{"displayName":"Grace"}`,
	})
	if got := middleware.AsAPIError(err).Status; got != http.StatusConflict {
		t.Errorf("status = %d, want %d", got, http.StatusConflict)
	}
	if store.profile.DisplayName != "Ada" {
		t.Error("a finished profile must not be rewritten through the wizard route")
	}
}

func TestCreateProfileRejects(t *testing.T) {
	cases := map[string]string{
		"invalid json":  `{`,
		"missing name":  `{}`,
		"blank name":    `{"displayName":"   "}`,
		"name too long": `{"displayName":"` + strings.Repeat("é", maxDisplayNameLen+1) + `"}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			store := &profileStore{}
			useFakeDB(t, store.fake(t))

			_, _, err := handleCreateProfile(context.Background(), requestContext{UID: "uid-1", Body: body})
			if got := middleware.AsAPIError(err).Status; got != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", got, http.StatusBadRequest)
			}
			if store.profile != nil {
				t.Error("an invalid request must not write anything")
			}
		})
	}
}

// The limit counts characters, not bytes, so a name in any script gets the same room.
func TestCreateProfileAcceptsAMaximumLengthNameInAnyScript(t *testing.T) {
	useFakeDB(t, (&profileStore{}).fake(t))

	body := `{"displayName":"` + strings.Repeat("é", maxDisplayNameLen) + `"}`
	if _, _, err := handleCreateProfile(context.Background(), requestContext{UID: "uid-1", Body: body}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// PUT /preferences
// ---------------------------------------------------------------------------

func TestPreferencesFinishOnboarding(t *testing.T) {
	store := &profileStore{profile: profileAt(stepProfile)}
	useFakeDB(t, store.fake(t))

	status, _, err := handleUpdatePreferences(context.Background(), requestContext{
		UID: "uid-1", Body: `{"goal":" Ship my side project "}`,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want %d", status, http.StatusOK)
	}
	if store.profile.Goal != "Ship my side project" {
		t.Errorf("goal = %q", store.profile.Goal)
	}
	if store.profile.InitializationStep != stepCompleted {
		t.Errorf("step = %d, want %d", store.profile.InitializationStep, stepCompleted)
	}
}

func TestPreferencesAcceptAnEmptyGoal(t *testing.T) {
	useFakeDB(t, (&profileStore{profile: profileAt(stepProfile)}).fake(t))

	if _, _, err := handleUpdatePreferences(context.Background(), requestContext{
		UID: "uid-1", Body: `{"goal":""}`,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPreferencesNeedAProfile(t *testing.T) {
	useFakeDB(t, (&profileStore{}).fake(t))

	_, _, err := handleUpdatePreferences(context.Background(), requestContext{
		UID: "uid-1", Body: `{"goal":"x"}`,
	})
	if got := middleware.AsAPIError(err).Status; got != http.StatusNotFound {
		t.Errorf("status = %d, want %d", got, http.StatusNotFound)
	}
}

func TestPreferencesReject(t *testing.T) {
	cases := map[string]string{
		"invalid json":  `{`,
		"missing goal":  `{}`,
		"goal too long": `{"goal":"` + strings.Repeat("a", maxGoalLen+1) + `"}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			useFakeDB(t, (&profileStore{profile: profileAt(stepProfile)}).fake(t))

			_, _, err := handleUpdatePreferences(context.Background(), requestContext{UID: "uid-1", Body: body})
			if got := middleware.AsAPIError(err).Status; got != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", got, http.StatusBadRequest)
			}
		})
	}
}

// Saving an earlier step from settings must never reopen a finished wizard.
func TestRaiseStepNeverGoesBackwards(t *testing.T) {
	if got := raiseStep(stepPreferences, stepProfile); got != stepPreferences {
		t.Errorf("raiseStep(%d, %d) = %d", stepPreferences, stepProfile, got)
	}
	if got := raiseStep(0, stepProfile); got != stepProfile {
		t.Errorf("raiseStep(0, %d) = %d", stepProfile, got)
	}
}

// ---------------------------------------------------------------------------
// PATCH /profile and GET /me
// ---------------------------------------------------------------------------

func TestUpdateProfileChangesTheName(t *testing.T) {
	store := &profileStore{profile: profileAt(stepCompleted)}
	useFakeDB(t, store.fake(t))

	if _, _, err := handleUpdateProfile(context.Background(), requestContext{
		UID: "uid-1", Body: `{"displayName":"Grace"}`,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if store.profile.DisplayName != "Grace" {
		t.Errorf("displayName = %q, want Grace", store.profile.DisplayName)
	}
}

func TestUpdateProfileRejects(t *testing.T) {
	cases := map[string]struct {
		profile    *Profile
		body       string
		wantStatus int
	}{
		"nothing to change": {profileAt(stepCompleted), `{}`, http.StatusBadRequest},
		"blank name":        {profileAt(stepCompleted), `{"displayName":""}`, http.StatusBadRequest},
		"no profile":        {nil, `{"displayName":"Grace"}`, http.StatusNotFound},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			useFakeDB(t, (&profileStore{profile: testCase.profile}).fake(t))

			_, _, err := handleUpdateProfile(context.Background(), requestContext{UID: "uid-1", Body: testCase.body})
			if got := middleware.AsAPIError(err).Status; got != testCase.wantStatus {
				t.Errorf("status = %d, want %d", got, testCase.wantStatus)
			}
		})
	}
}

func TestGetMeReportsTheStep(t *testing.T) {
	cases := map[string]struct {
		profile         *Profile
		wantStep        int
		wantInitialized bool
	}{
		"new user":        {nil, 0, false},
		"part-way":        {profileAt(stepProfile), stepProfile, false},
		"finished":        {profileAt(stepCompleted), stepCompleted, true},
		"deleted profile": {&Profile{IsActive: false, InitializationStep: stepCompleted}, 0, false},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			useFakeDB(t, (&profileStore{profile: testCase.profile}).fake(t))

			status, body, err := handleGetMe(context.Background(), requestContext{UID: "uid-1", Email: "a@b.c"})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if status != http.StatusOK {
				t.Errorf("status = %d, want 200: a new user is not an error", status)
			}
			me := body.(map[string]interface{})
			if me["initializationStep"] != testCase.wantStep {
				t.Errorf("initializationStep = %v, want %d", me["initializationStep"], testCase.wantStep)
			}
			if me["initialized"] != testCase.wantInitialized {
				t.Errorf("initialized = %v, want %v", me["initialized"], testCase.wantInitialized)
			}
		})
	}
}

func TestUserPK(t *testing.T) {
	if got := userPK("usr_8899aabb"); got != "USER#usr_8899aabb" {
		t.Errorf("userPK = %q, want USER#usr_8899aabb", got)
	}
}

// ---------------------------------------------------------------------------
// DELETE /me
// ---------------------------------------------------------------------------

// useFakeAuthDelete swaps the Firebase identity delete for the duration of a test, and
// records the uids it was asked to remove.
func useFakeAuthDelete(t *testing.T, err error) *[]string {
	t.Helper()

	var called []string
	original := deleteAuthUser
	deleteAuthUser = func(ctx context.Context, uid string) error {
		called = append(called, uid)
		return err
	}
	t.Cleanup(func() { deleteAuthUser = original })

	return &called
}

// userItems builds count PK/SK pairs in the shape the partition query projects.
func userItems(uid string, count int) []map[string]types.AttributeValue {
	items := make([]map[string]types.AttributeValue, 0, count)
	for index := 0; index < count; index++ {
		items = append(items, map[string]types.AttributeValue{
			"PK": &types.AttributeValueMemberS{Value: userPK(uid)},
			"SK": &types.AttributeValueMemberS{Value: itemSKPrefix + "0190a0b0-0000-7000-8000-" + strconv.Itoa(index)},
		})
	}
	return items
}

func TestDeleteAccountRemovesEveryItemThenTheIdentity(t *testing.T) {
	const uid = "user-1"

	fake := &fakeDynamo{
		queryFunc: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			return &dynamodb.QueryOutput{Items: userItems(uid, 60)}, nil
		},
	}
	useFakeDB(t, fake)
	authCalls := useFakeAuthDelete(t, nil)

	status, body, err := handleDeleteAccount(context.Background(), requestContext{
		UID:  uid,
		Body: confirmedDeleteBody,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want %d", status, http.StatusOK)
	}

	// 60 items cannot go in one BatchWriteItem, so the 25-item cap has to be respected.
	if len(fake.batchCalls) != 3 {
		t.Fatalf("made %d batch calls for 60 items, want 3", len(fake.batchCalls))
	}
	deleted := 0
	for _, call := range fake.batchCalls {
		requests := call.RequestItems[tableName]
		if len(requests) > batchWriteMax {
			t.Errorf("batch carried %d items, over the %d cap", len(requests), batchWriteMax)
		}
		for _, request := range requests {
			if request.DeleteRequest == nil {
				t.Fatal("account deletion must issue deletes, not puts")
			}
			deleted++
		}
	}
	if deleted != 60 {
		t.Errorf("deleted %d items, want 60", deleted)
	}

	if got := body.(map[string]interface{})["itemsDeleted"]; got != 60 {
		t.Errorf("itemsDeleted = %v, want 60", got)
	}
	if len(*authCalls) != 1 || (*authCalls)[0] != uid {
		t.Errorf("auth deletes = %v, want one call for %q", *authCalls, uid)
	}
}

func TestDeleteAccountQueriesOnlyTheCallersPartition(t *testing.T) {
	fake := &fakeDynamo{}
	useFakeDB(t, fake)
	useFakeAuthDelete(t, nil)

	if _, _, err := handleDeleteAccount(context.Background(), requestContext{
		UID:  "user-1",
		Body: confirmedDeleteBody,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fake.queryCalls) != 1 {
		t.Fatalf("made %d queries, want 1", len(fake.queryCalls))
	}
	pk := fake.queryCalls[0].ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value
	if pk != userPK("user-1") {
		t.Errorf("queried partition %q, want %q", pk, userPK("user-1"))
	}
}

func TestDeleteAccountRequiresConfirmation(t *testing.T) {
	cases := map[string]string{
		"empty body":   "",
		"no confirm":   "{}",
		"wrong value":  `{"confirm":"delete"}`,
		"invalid json": "{",
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeDynamo{}
			useFakeDB(t, fake)
			authCalls := useFakeAuthDelete(t, nil)

			_, _, err := handleDeleteAccount(context.Background(), requestContext{UID: "user-1", Body: body})
			if err == nil {
				t.Fatal("an unconfirmed delete must be refused")
			}
			if status := middleware.AsAPIError(err).Status; status != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", status, http.StatusBadRequest)
			}
			// Nothing may be touched before the confirmation is accepted.
			if len(fake.batchCalls) != 0 || len(*authCalls) != 0 {
				t.Error("an unconfirmed delete must not touch data or the identity")
			}
		})
	}
}

// The identity must outlive a failed data delete: if it went first, a user whose records
// survived could no longer sign in to retry, and the data would be stranded.
func TestDeleteAccountKeepsIdentityWhenDataDeleteFails(t *testing.T) {
	fake := &fakeDynamo{
		queryFunc: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			return &dynamodb.QueryOutput{Items: userItems("user-1", 3)}, nil
		},
		batchFunc: func(input *dynamodb.BatchWriteItemInput) (*dynamodb.BatchWriteItemOutput, error) {
			return nil, errors.New("table unavailable")
		},
	}
	useFakeDB(t, fake)
	authCalls := useFakeAuthDelete(t, nil)

	_, _, err := handleDeleteAccount(context.Background(), requestContext{
		UID:  "user-1",
		Body: confirmedDeleteBody,
	})
	if err == nil {
		t.Fatal("a failed data delete must surface as an error")
	}
	if status := middleware.AsAPIError(err).Status; status != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", status, http.StatusInternalServerError)
	}
	if len(*authCalls) != 0 {
		t.Error("the identity must survive so the client can retry the deletion")
	}
}

func TestDeleteAccountOnAlreadyEmptyAccountSucceeds(t *testing.T) {
	fake := &fakeDynamo{}
	useFakeDB(t, fake)
	authCalls := useFakeAuthDelete(t, nil)

	status, body, err := handleDeleteAccount(context.Background(), requestContext{
		UID:  "user-1",
		Body: confirmedDeleteBody,
	})
	if err != nil {
		t.Fatalf("retrying a finished deletion must succeed, got %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want %d", status, http.StatusOK)
	}
	if got := body.(map[string]interface{})["itemsDeleted"]; got != 0 {
		t.Errorf("itemsDeleted = %v, want 0", got)
	}
	// No items to remove, so no batch call is worth making.
	if len(fake.batchCalls) != 0 {
		t.Errorf("made %d batch calls for an empty partition, want 0", len(fake.batchCalls))
	}
	if len(*authCalls) != 1 {
		t.Error("the identity must still be removed when no data remains")
	}
}

// BatchWriteItem sheds writes under load by returning them, without an error, so an
// unretried batch would silently leave a user's records in the table.
func TestDeleteBatchResubmitsUnprocessedItems(t *testing.T) {
	attempt := 0
	fake := &fakeDynamo{
		queryFunc: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			return &dynamodb.QueryOutput{Items: userItems("user-1", 2)}, nil
		},
		batchFunc: func(input *dynamodb.BatchWriteItemInput) (*dynamodb.BatchWriteItemOutput, error) {
			attempt++
			if attempt == 1 {
				// One of the two was shed; it must come back.
				return &dynamodb.BatchWriteItemOutput{
					UnprocessedItems: map[string][]types.WriteRequest{
						tableName: input.RequestItems[tableName][:1],
					},
				}, nil
			}
			return &dynamodb.BatchWriteItemOutput{}, nil
		},
	}
	useFakeDB(t, fake)
	useFakeAuthDelete(t, nil)

	if _, _, err := handleDeleteAccount(context.Background(), requestContext{
		UID:  "user-1",
		Body: confirmedDeleteBody,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if attempt != 2 {
		t.Errorf("made %d batch attempts, want 2 (the shed item resubmitted)", attempt)
	}
}

func TestDeleteBatchGivesUpOnPersistentlyUnprocessedItems(t *testing.T) {
	fake := &fakeDynamo{
		queryFunc: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			return &dynamodb.QueryOutput{Items: userItems("user-1", 1)}, nil
		},
		batchFunc: func(input *dynamodb.BatchWriteItemInput) (*dynamodb.BatchWriteItemOutput, error) {
			return &dynamodb.BatchWriteItemOutput{UnprocessedItems: input.RequestItems}, nil
		},
	}
	useFakeDB(t, fake)
	authCalls := useFakeAuthDelete(t, nil)

	_, _, err := handleDeleteAccount(context.Background(), requestContext{
		UID:  "user-1",
		Body: confirmedDeleteBody,
	})
	if err == nil {
		t.Fatal("items that never get written must not be reported as deleted")
	}
	if len(*authCalls) != 0 {
		t.Error("the identity must survive data that was not fully removed")
	}
}

func TestDeleteAccountReportsIdentityFailure(t *testing.T) {
	useFakeDB(t, &fakeDynamo{})
	useFakeAuthDelete(t, errors.New("firebase unavailable"))

	_, _, err := handleDeleteAccount(context.Background(), requestContext{
		UID:  "user-1",
		Body: confirmedDeleteBody,
	})
	if err == nil {
		t.Fatal("a failed identity delete must surface as an error")
	}
	if status := middleware.AsAPIError(err).Status; status != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", status, http.StatusInternalServerError)
	}
}
