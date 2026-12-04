package main

// Items are the sample resource: a user-owned list with create, read, update, delete and
// paging. They exist to be copied. To add your own entity (say, "notes"):
//
//  1. Copy this file to note.go and item_test.go to note_test.go, and rename Item/item.
//  2. Pick an SK prefix ("NOTE#") and add it beside itemSKPrefix in db.go, with a key
//     helper like itemKey. Keep the PK as userPK(uid): deleteUserData only finds what is
//     under the user's partition.
//  3. Register the routes in main.go. They are paid unless you say otherwise.
//  4. Document the routes in docs/openapi.yaml (openapi_test.go fails until you do) and
//     the item shape in docs/DATA_MODEL.md.
//
// The conventions worth keeping when you copy it:
//   - Every item carries entityType, createdAt, updatedAt, isActive and version.
//   - Deletes are soft (isActive=false), and every read filters them out.
//   - Writes are conditional, so a missing or deleted item is a 404 rather than a
//     silently recreated one, and a stale version is a 409.
//   - Lists page with an opaque cursor rather than returning everything.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/google/uuid"

	"appstarter/api/middleware"
)

const (
	maxItemTitleLen = 120
	maxItemNotesLen = 2000

	defaultItemPageSize = 50
	maxItemPageSize     = 100
)

// Item is an ITEM# item as stored in DynamoDB; the same shape is returned to the client.
type Item struct {
	PK         string `json:"-" dynamodbav:"PK"`
	SK         string `json:"-" dynamodbav:"SK"`
	EntityType string `json:"entityType" dynamodbav:"entityType"`
	ItemID     string `json:"itemId" dynamodbav:"itemId"`
	Title      string `json:"title" dynamodbav:"title"`
	Notes      string `json:"notes" dynamodbav:"notes"`
	Done       bool   `json:"done" dynamodbav:"done"`
	CreatedAt  string `json:"createdAt" dynamodbav:"createdAt"`
	UpdatedAt  string `json:"updatedAt" dynamodbav:"updatedAt"`
	IsActive   bool   `json:"isActive" dynamodbav:"isActive"`
	Version    int    `json:"version" dynamodbav:"version"`
}

type createItemRequest struct {
	Title *string `json:"title"`
	Notes *string `json:"notes"`
}

// updateItemRequest uses pointers so "not sent" and "set to empty/false" differ. Version
// is optional: a client that sends it gets a 409 instead of overwriting an edit made
// elsewhere since it last read the item.
type updateItemRequest struct {
	Title   *string `json:"title"`
	Notes   *string `json:"notes"`
	Done    *bool   `json:"done"`
	Version *int    `json:"version"`
}

// handleListItems returns one page of the caller's items, newest first.
//
// Item ids are UUIDv7, which sort by creation time, so reading the partition backwards
// is newest first with no index. Deleted items are dropped by a filter, and DynamoDB
// applies Limit before the filter: a page can come back shorter than limit, even empty,
// while more remain. nextCursor is therefore the only signal that the list is finished,
// and clients must keep going until it is null rather than stopping at a short page.
func handleListItems(ctx context.Context, rc requestContext) (int, interface{}, error) {
	limit, err := parsePageSize(rc.Query["limit"])
	if err != nil {
		return 0, nil, err
	}

	input := &dynamodb.QueryInput{
		TableName:              aws.String(tableName),
		KeyConditionExpression: aws.String("PK = :pk AND begins_with(SK, :prefix)"),
		FilterExpression:       aws.String("#isActive = :true"),
		ScanIndexForward:       aws.Bool(false),
		Limit:                  aws.Int32(int32(limit)),
		ExpressionAttributeNames: map[string]string{
			"#isActive": "isActive",
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk":     &types.AttributeValueMemberS{Value: userPK(rc.UID)},
			":prefix": &types.AttributeValueMemberS{Value: itemSKPrefix},
			":true":   &types.AttributeValueMemberBOOL{Value: true},
		},
	}

	if cursor := rc.Query["cursor"]; cursor != "" {
		startKey, err := decodeCursor(cursor, rc.UID, itemSKPrefix)
		if err != nil {
			return 0, nil, err
		}
		input.ExclusiveStartKey = startKey
	}

	output, err := db.Query(ctx, input)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("query items: %w", err))
	}

	items := make([]Item, 0, len(output.Items))
	if err := attributevalue.UnmarshalListOfMaps(output.Items, &items); err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("unmarshal items: %w", err))
	}

	var nextCursor *string
	if len(output.LastEvaluatedKey) > 0 {
		encoded, err := encodeCursor(output.LastEvaluatedKey)
		if err != nil {
			return 0, nil, middleware.Internal(fmt.Errorf("encode cursor: %w", err))
		}
		nextCursor = &encoded
	}

	return http.StatusOK, map[string]interface{}{
		"items":      items,
		"nextCursor": nextCursor,
	}, nil
}

func handleCreateItem(ctx context.Context, rc requestContext) (int, interface{}, error) {
	var request createItemRequest
	if err := json.Unmarshal([]byte(rc.Body), &request); err != nil {
		return 0, nil, middleware.BadRequest("invalid request body")
	}
	if request.Title == nil {
		return 0, nil, middleware.BadRequest("title is required")
	}
	title, err := validateItemTitle(*request.Title)
	if err != nil {
		return 0, nil, err
	}
	notes := ""
	if request.Notes != nil {
		if notes, err = validateItemNotes(*request.Notes); err != nil {
			return 0, nil, err
		}
	}

	id, err := uuid.NewV7()
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("generate item id: %w", err))
	}
	itemID := id.String()

	now := nowStamp()
	item := Item{
		PK:         userPK(rc.UID),
		SK:         itemSKPrefix + itemID,
		EntityType: "item",
		ItemID:     itemID,
		Title:      title,
		Notes:      notes,
		CreatedAt:  now,
		UpdatedAt:  now,
		IsActive:   true,
		Version:    1,
	}

	stored, err := attributevalue.MarshalMap(item)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("marshal item: %w", err))
	}

	// The condition can only fail on a UUID collision, but a put without it would turn
	// that into a silent overwrite of someone's item rather than a retryable 500.
	_, err = db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{{
			Put: &types.Put{
				TableName:           aws.String(tableName),
				Item:                stored,
				ConditionExpression: aws.String("attribute_not_exists(PK)"),
			},
		}},
	})
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("put item: %w", err))
	}

	return http.StatusCreated, item, nil
}

func handleGetItem(ctx context.Context, rc requestContext) (int, interface{}, error) {
	item, err := loadItem(ctx, rc.UID, rc.Params["id"])
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, item, nil
}

// handleUpdateItem edits the fields that were sent. It reads the item first, so a
// missing or deleted one is a clean 404, then writes with a condition on the version it
// read — which makes every update safe against a concurrent edit, whether or not the
// client asked for that check by sending a version of its own.
func handleUpdateItem(ctx context.Context, rc requestContext) (int, interface{}, error) {
	var request updateItemRequest
	if err := json.Unmarshal([]byte(rc.Body), &request); err != nil {
		return 0, nil, middleware.BadRequest("invalid request body")
	}
	if request.Title == nil && request.Notes == nil && request.Done == nil {
		return 0, nil, middleware.BadRequest("provide title, notes or done")
	}

	item, err := loadItem(ctx, rc.UID, rc.Params["id"])
	if err != nil {
		return 0, nil, err
	}
	if request.Version != nil && *request.Version != item.Version {
		return 0, nil, middleware.Conflict("item changed since it was read")
	}

	if request.Title != nil {
		if item.Title, err = validateItemTitle(*request.Title); err != nil {
			return 0, nil, err
		}
	}
	if request.Notes != nil {
		if item.Notes, err = validateItemNotes(*request.Notes); err != nil {
			return 0, nil, err
		}
	}
	if request.Done != nil {
		item.Done = *request.Done
	}

	if err := writeItemVersion(ctx, item); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, item, nil
}

// handleDeleteItem is a soft delete: the item stays in the table with isActive=false and
// drops out of every read. Account deletion is what removes it for good.
func handleDeleteItem(ctx context.Context, rc requestContext) (int, interface{}, error) {
	item, err := loadItem(ctx, rc.UID, rc.Params["id"])
	if err != nil {
		return 0, nil, err
	}

	item.IsActive = false
	if err := writeItemVersion(ctx, item); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, item, nil
}

// writeItemVersion stores item as the next version of the one that was read. The
// condition is what turns two racing edits into one success and one 409, instead of
// the second quietly erasing the first.
func writeItemVersion(ctx context.Context, item *Item) error {
	readVersion := item.Version
	item.Version = readVersion + 1
	item.UpdatedAt = nowStamp()

	stored, err := attributevalue.MarshalMap(item)
	if err != nil {
		return middleware.Internal(fmt.Errorf("marshal item: %w", err))
	}

	_, err = db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{{
			Put: &types.Put{
				TableName:           aws.String(tableName),
				Item:                stored,
				ConditionExpression: aws.String("attribute_exists(PK) AND #isActive = :true AND #version = :read"),
				ExpressionAttributeNames: map[string]string{
					"#isActive": "isActive",
					"#version":  "version",
				},
				ExpressionAttributeValues: map[string]types.AttributeValue{
					":true": &types.AttributeValueMemberBOOL{Value: true},
					":read": numberValue(readVersion),
				},
			},
		}},
	})
	if err != nil {
		if conditionFailedAt(err, -1) {
			return middleware.Conflict("item changed since it was read")
		}
		return middleware.Internal(fmt.Errorf("put item: %w", err))
	}
	return nil
}

// loadItem returns the caller's active item, or a 404. An id that is not a UUID cannot
// name an item, so it is a 404 too rather than a 400: the caller asked for something
// that does not exist, however they spelled it.
func loadItem(ctx context.Context, uid, itemID string) (*Item, error) {
	if _, err := uuid.Parse(itemID); err != nil {
		return nil, middleware.NotFoundMessage("item not found")
	}

	output, err := db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(tableName),
		Key:       itemKey(uid, itemID),
	})
	if err != nil {
		return nil, middleware.Internal(fmt.Errorf("get item: %w", err))
	}
	if output.Item == nil {
		return nil, middleware.NotFoundMessage("item not found")
	}

	var item Item
	if err := attributevalue.UnmarshalMap(output.Item, &item); err != nil {
		return nil, middleware.Internal(fmt.Errorf("unmarshal item: %w", err))
	}
	if !item.IsActive {
		return nil, middleware.NotFoundMessage("item not found")
	}
	return &item, nil
}

func validateItemTitle(raw string) (string, error) {
	title := strings.TrimSpace(raw)
	if title == "" {
		return "", middleware.BadRequest("title must not be empty")
	}
	if utf8.RuneCountInString(title) > maxItemTitleLen {
		return "", middleware.BadRequest(fmt.Sprintf("title must be at most %d characters", maxItemTitleLen))
	}
	return title, nil
}

func validateItemNotes(raw string) (string, error) {
	notes := strings.TrimSpace(raw)
	if utf8.RuneCountInString(notes) > maxItemNotesLen {
		return "", middleware.BadRequest(fmt.Sprintf("notes must be at most %d characters", maxItemNotesLen))
	}
	return notes, nil
}

// parsePageSize reads the optional limit query parameter shared by every paged list.
func parsePageSize(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultItemPageSize, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > maxItemPageSize {
		return 0, middleware.BadRequest(fmt.Sprintf("limit must be between 1 and %d", maxItemPageSize))
	}
	return limit, nil
}

// encodeCursor turns DynamoDB's LastEvaluatedKey into an opaque, URL-safe string. Only
// string key attributes are expected; the table's keys are PK and SK.
func encodeCursor(key map[string]types.AttributeValue) (string, error) {
	plain := make(map[string]string, len(key))
	for name, value := range key {
		str, ok := value.(*types.AttributeValueMemberS)
		if !ok {
			return "", fmt.Errorf("key attribute %q is not a string", name)
		}
		plain[name] = str.Value
	}

	payload, err := json.Marshal(plain)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

// decodeCursor reverses encodeCursor, and refuses any cursor that does not point into
// the caller's own collection. The key condition already pins the query to the caller's
// PK, and DynamoDB rejects a start key outside it, so this is not what keeps tenants
// apart. It is what turns a tampered or stale cursor into a clean 400 instead of a 500,
// and stops a cursor from one list being replayed against another.
func decodeCursor(cursor, uid, skPrefix string) (map[string]types.AttributeValue, error) {
	invalid := middleware.BadRequest("cursor is not valid")

	payload, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, invalid
	}

	var plain map[string]string
	if err := json.Unmarshal(payload, &plain); err != nil {
		return nil, invalid
	}
	if len(plain) != 2 || plain["PK"] != userPK(uid) || !strings.HasPrefix(plain["SK"], skPrefix) {
		return nil, invalid
	}

	return map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: plain["PK"]},
		"SK": &types.AttributeValueMemberS{Value: plain["SK"]},
	}, nil
}
