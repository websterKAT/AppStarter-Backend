package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// dynamoAPI is the subset of the DynamoDB client the handlers use, so tests can
// substitute a fake. Add a method here (and to fakeDynamo in db_test.go) before calling
// it from a handler.
type dynamoAPI interface {
	GetItem(ctx context.Context, params *dynamodb.GetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	Query(ctx context.Context, params *dynamodb.QueryInput, optFns ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	TransactWriteItems(ctx context.Context, params *dynamodb.TransactWriteItemsInput, optFns ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
	BatchWriteItem(ctx context.Context, params *dynamodb.BatchWriteItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error)
}

var db dynamoAPI

// Sort keys. Singletons are a fixed SK; collections are a prefix plus an id, so one
// begins_with query reads the whole collection. docs/DATA_MODEL.md lists them all.
const (
	profileSK       = "PROFILE"
	subscriptionSK  = "SUBSCRIPTION"
	complimentarySK = "COMPLIMENTARY"
	itemSKPrefix    = "ITEM#"
)

// userPK is the partition every item a user owns lives under. Scoping every key to the
// verified uid is the whole of tenant isolation: there is no query a handler can build
// from rc.UID that reaches another user's data.
func userPK(uid string) string {
	return "USER#" + uid
}

func singletonKey(uid, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: userPK(uid)},
		"SK": &types.AttributeValueMemberS{Value: sk},
	}
}

func profileKey(uid string) map[string]types.AttributeValue {
	return singletonKey(uid, profileSK)
}

func subscriptionKey(uid string) map[string]types.AttributeValue {
	return singletonKey(uid, subscriptionSK)
}

func complimentaryKey(uid string) map[string]types.AttributeValue {
	return singletonKey(uid, complimentarySK)
}

func itemKey(uid, itemID string) map[string]types.AttributeValue {
	return singletonKey(uid, itemSKPrefix+itemID)
}

func nowStamp() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func numberValue(value int) *types.AttributeValueMemberN {
	return &types.AttributeValueMemberN{Value: strconv.Itoa(value)}
}

// queryAll drains every page of a query. Only use it where the result is bounded by one
// user's data; anything a user can grow without limit should page (see handleListItems).
func queryAll(ctx context.Context, input *dynamodb.QueryInput) ([]map[string]types.AttributeValue, error) {
	var items []map[string]types.AttributeValue

	for {
		output, err := db.Query(ctx, input)
		if err != nil {
			return nil, err
		}

		items = append(items, output.Items...)
		if len(output.LastEvaluatedKey) == 0 {
			return items, nil
		}
		input.ExclusiveStartKey = output.LastEvaluatedKey
	}
}

// conditionFailedAt reports whether a write failed its condition check. A
// TransactWriteItems failure reports one reason per item, positionally, so index
// identifies which condition failed; -1 matches any.
func conditionFailedAt(err error, index int) bool {
	var singleWrite *types.ConditionalCheckFailedException
	if errors.As(err, &singleWrite) {
		return true
	}

	var canceled *types.TransactionCanceledException
	if !errors.As(err, &canceled) {
		return false
	}

	for position, reason := range canceled.CancellationReasons {
		if reason.Code == nil || *reason.Code != "ConditionalCheckFailed" {
			continue
		}
		if index < 0 || position == index {
			return true
		}
	}
	return false
}

// BatchWriteItem caps a request at 25 items, and reports writes it shed under load as
// UnprocessedItems rather than as an error — so a batch is only durable once the
// leftovers come back empty.
const (
	batchWriteMax      = 25
	batchWriteAttempts = 5
	batchRetryDelay    = 50 * time.Millisecond
)

// deleteUserData erases every item a user owns and reports how many it removed.
//
// Every entity is stored under the same PK, so one query over the partition finds all of
// it and there is no second place in the table for a stray record to survive. Keep it
// that way when you add entities: anything stored outside USER#<uid> is something this
// function cannot find. The delete is hard, not the isActive=false the per-entity
// handlers use: a soft delete would leave the user's content readable in the table,
// which is not what "delete my account" promises.
//
// Re-running this on a user who has already been erased is a no-op, which is what makes
// a failed deletion safe for the client to retry.
func deleteUserData(ctx context.Context, uid string) (int, error) {
	// Only the keys are needed to delete, and projecting them keeps a large account from
	// being read into memory in full just to be thrown away.
	keys, err := queryAll(ctx, &dynamodb.QueryInput{
		TableName:              aws.String(tableName),
		KeyConditionExpression: aws.String("PK = :pk"),
		ProjectionExpression:   aws.String("PK, SK"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": &types.AttributeValueMemberS{Value: userPK(uid)},
		},
	})
	if err != nil {
		return 0, fmt.Errorf("query user partition: %w", err)
	}

	for start := 0; start < len(keys); start += batchWriteMax {
		end := start + batchWriteMax
		if end > len(keys) {
			end = len(keys)
		}

		requests := make([]types.WriteRequest, 0, end-start)
		for _, key := range keys[start:end] {
			requests = append(requests, types.WriteRequest{
				DeleteRequest: &types.DeleteRequest{Key: key},
			})
		}

		if err := deleteBatch(ctx, requests); err != nil {
			// Report the count that did land: the caller logs it, and the items already
			// gone stay gone whether or not the client retries.
			return start, err
		}
	}

	return len(keys), nil
}

// deleteBatch submits one batch and resubmits whatever DynamoDB hands back, backing off
// between attempts so a throttled table is given room rather than hammered.
func deleteBatch(ctx context.Context, requests []types.WriteRequest) error {
	pending := requests

	for attempt := 0; attempt < batchWriteAttempts; attempt++ {
		output, err := db.BatchWriteItem(ctx, &dynamodb.BatchWriteItemInput{
			RequestItems: map[string][]types.WriteRequest{tableName: pending},
		})
		if err != nil {
			return err
		}

		pending = output.UnprocessedItems[tableName]
		if len(pending) == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(batchRetryDelay << attempt):
		}
	}

	return fmt.Errorf("%d items still unwritten after %d attempts", len(pending), batchWriteAttempts)
}
