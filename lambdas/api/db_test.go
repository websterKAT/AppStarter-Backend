package main

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fakeDynamo stands in for the DynamoDB client. Unset hooks return empty results.
type fakeDynamo struct {
	getItemFunc  func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error)
	queryFunc    func(*dynamodb.QueryInput) (*dynamodb.QueryOutput, error)
	transactFunc func(*dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error)
	batchFunc    func(*dynamodb.BatchWriteItemInput) (*dynamodb.BatchWriteItemOutput, error)

	transactCalls []*dynamodb.TransactWriteItemsInput
	queryCalls    []*dynamodb.QueryInput
	batchCalls    []*dynamodb.BatchWriteItemInput
}

func (f *fakeDynamo) GetItem(ctx context.Context, params *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if f.getItemFunc == nil {
		return &dynamodb.GetItemOutput{}, nil
	}
	return f.getItemFunc(params)
}

func (f *fakeDynamo) Query(ctx context.Context, params *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	f.queryCalls = append(f.queryCalls, params)
	if f.queryFunc == nil {
		return &dynamodb.QueryOutput{}, nil
	}
	return f.queryFunc(params)
}

func (f *fakeDynamo) TransactWriteItems(ctx context.Context, params *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	f.transactCalls = append(f.transactCalls, params)
	if f.transactFunc == nil {
		return &dynamodb.TransactWriteItemsOutput{}, nil
	}
	return f.transactFunc(params)
}

func (f *fakeDynamo) BatchWriteItem(ctx context.Context, params *dynamodb.BatchWriteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error) {
	f.batchCalls = append(f.batchCalls, params)
	if f.batchFunc == nil {
		return &dynamodb.BatchWriteItemOutput{}, nil
	}
	return f.batchFunc(params)
}

// useFakeDB swaps the package-level client for the duration of a test.
func useFakeDB(t *testing.T, fake *fakeDynamo) {
	t.Helper()

	originalDB, originalTable := db, tableName
	db, tableName = fake, "test-table"
	t.Cleanup(func() { db, tableName = originalDB, originalTable })
}

func mustMarshal(t *testing.T, value interface{}) map[string]types.AttributeValue {
	t.Helper()

	item, err := attributevalue.MarshalMap(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return item
}

func TestQueryAllFollowsPagination(t *testing.T) {
	page := 0
	fake := &fakeDynamo{
		queryFunc: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			page++
			if page == 1 {
				return &dynamodb.QueryOutput{
					Items:            []map[string]types.AttributeValue{{"n": &types.AttributeValueMemberN{Value: "1"}}},
					LastEvaluatedKey: map[string]types.AttributeValue{"PK": &types.AttributeValueMemberS{Value: "x"}},
				}, nil
			}
			return &dynamodb.QueryOutput{
				Items: []map[string]types.AttributeValue{{"n": &types.AttributeValueMemberN{Value: "2"}}},
			}, nil
		},
	}
	useFakeDB(t, fake)

	items, err := queryAll(context.Background(), &dynamodb.QueryInput{TableName: aws.String(tableName)})
	if err != nil {
		t.Fatalf("queryAll returned %v", err)
	}
	if len(items) != 2 {
		t.Errorf("got %d items across pages, want 2", len(items))
	}
	if page != 2 {
		t.Errorf("made %d queries, want 2", page)
	}
}

func TestConditionFailedAtMatchesPosition(t *testing.T) {
	failed := "ConditionalCheckFailed"
	none := "None"
	err := &types.TransactionCanceledException{
		CancellationReasons: []types.CancellationReason{
			{Code: &none},
			{Code: &failed},
		},
	}

	if conditionFailedAt(err, 0) {
		t.Error("index 0 did not fail its condition; want false")
	}
	if !conditionFailedAt(err, 1) {
		t.Error("index 1 failed its condition; want true")
	}
	if !conditionFailedAt(err, -1) {
		t.Error("index -1 matches any failure; want true")
	}
}

func TestConditionFailedAtHandlesSingleWrite(t *testing.T) {
	if !conditionFailedAt(&types.ConditionalCheckFailedException{}, 0) {
		t.Error("a plain conditional check failure should be reported")
	}
	if conditionFailedAt(errors.New("throttled"), 0) {
		t.Error("unrelated errors must not be reported as condition failures")
	}
}
