package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"appstarter/api/middleware"
)

// itemStore fakes the ITEM# collection of one user closely enough to exercise the
// handlers: puts honour the conditions the handlers set, and queries walk the items in
// SK order with Limit applied before the isActive filter, as DynamoDB does.
type itemStore struct {
	items map[string]Item // by SK
}

func newItemStore() *itemStore {
	return &itemStore{items: map[string]Item{}}
}

func (s *itemStore) fake(t *testing.T) *fakeDynamo {
	t.Helper()

	return &fakeDynamo{
		getItemFunc: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			sk := input.Key["SK"].(*types.AttributeValueMemberS).Value
			item, ok := s.items[sk]
			if !ok || input.Key["PK"].(*types.AttributeValueMemberS).Value != item.PK {
				return &dynamodb.GetItemOutput{}, nil
			}
			return &dynamodb.GetItemOutput{Item: mustMarshal(t, item)}, nil
		},
		transactFunc: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			put := input.TransactItems[0].Put
			var next Item
			if err := attributevalue.UnmarshalMap(put.Item, &next); err != nil {
				t.Fatalf("unmarshal put: %v", err)
			}
			current, exists := s.items[next.SK]

			condition := *put.ConditionExpression
			switch {
			case condition == "attribute_not_exists(PK)":
				if exists {
					return nil, conditionFailed()
				}
			default:
				read := put.ExpressionAttributeValues[":read"].(*types.AttributeValueMemberN).Value
				if !exists || !current.IsActive || read != itoa(current.Version) {
					return nil, conditionFailed()
				}
			}
			s.items[next.SK] = next
			return &dynamodb.TransactWriteItemsOutput{}, nil
		},
		queryFunc: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			pk := input.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value

			keys := make([]string, 0, len(s.items))
			for sk, item := range s.items {
				if item.PK == pk {
					keys = append(keys, sk)
				}
			}
			sort.Sort(sort.Reverse(sort.StringSlice(keys)))

			start := 0
			if input.ExclusiveStartKey != nil {
				after := input.ExclusiveStartKey["SK"].(*types.AttributeValueMemberS).Value
				for start < len(keys) && keys[start] >= after {
					start++
				}
			}

			limit := int(*input.Limit)
			end := start + limit
			if end > len(keys) {
				end = len(keys)
			}

			output := &dynamodb.QueryOutput{}
			for _, sk := range keys[start:end] {
				if item := s.items[sk]; item.IsActive {
					output.Items = append(output.Items, mustMarshal(t, item))
				}
			}
			if end < len(keys) {
				output.LastEvaluatedKey = map[string]types.AttributeValue{
					"PK": &types.AttributeValueMemberS{Value: pk},
					"SK": &types.AttributeValueMemberS{Value: keys[end-1]},
				}
			}
			return output, nil
		},
	}
}

func itoa(value int) string {
	return numberValue(value).Value
}

func createItem(t *testing.T, title string) Item {
	t.Helper()

	status, body, err := handleCreateItem(context.Background(), requestContext{
		UID: "uid-1", Body: `{"title":` + quote(title) + `}`,
	})
	if err != nil {
		t.Fatalf("create item: %v", err)
	}
	if status != http.StatusCreated {
		t.Fatalf("create item: status = %d", status)
	}
	return body.(Item)
}

func quote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func listItems(t *testing.T, query map[string]string) ([]Item, *string) {
	t.Helper()

	_, body, err := handleListItems(context.Background(), requestContext{UID: "uid-1", Query: query})
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	page := body.(map[string]interface{})
	return page["items"].([]Item), page["nextCursor"].(*string)
}

func TestCreateItem(t *testing.T) {
	store := newItemStore()
	useFakeDB(t, store.fake(t))

	status, body, err := handleCreateItem(context.Background(), requestContext{
		UID: "uid-1", Body: `{"title":"  Buy milk  ","notes":"2 litres"}`,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusCreated {
		t.Errorf("status = %d, want %d", status, http.StatusCreated)
	}

	item := body.(Item)
	if item.Title != "Buy milk" || item.Notes != "2 litres" {
		t.Errorf("title = %q, notes = %q", item.Title, item.Notes)
	}
	if item.Version != 1 || !item.IsActive || item.Done || item.EntityType != "item" {
		t.Errorf("unexpected audit fields: %+v", item)
	}
	stored, ok := store.items[itemSKPrefix+item.ItemID]
	if !ok {
		t.Fatal("the item was not stored under ITEM#<itemId>")
	}
	if stored.PK != userPK("uid-1") {
		t.Errorf("stored under %q, want the caller's partition", stored.PK)
	}
}

func TestCreateItemRejects(t *testing.T) {
	cases := map[string]string{
		"invalid json":   `{`,
		"missing title":  `{}`,
		"blank title":    `{"title":"  "}`,
		"title too long": `{"title":"` + strings.Repeat("x", maxItemTitleLen+1) + `"}`,
		"notes too long": `{"title":"ok","notes":"` + strings.Repeat("x", maxItemNotesLen+1) + `"}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			store := newItemStore()
			useFakeDB(t, store.fake(t))

			_, _, err := handleCreateItem(context.Background(), requestContext{UID: "uid-1", Body: body})
			if got := middleware.AsAPIError(err).Status; got != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", got, http.StatusBadRequest)
			}
			if len(store.items) != 0 {
				t.Error("an invalid request must not write anything")
			}
		})
	}
}

// UUIDv7 ids sort by creation time, which is what makes a backwards query newest first.
func TestListItemsNewestFirstAcrossPages(t *testing.T) {
	useFakeDB(t, newItemStore().fake(t))

	var created []string
	for _, title := range []string{"one", "two", "three", "four", "five"} {
		created = append(created, createItem(t, title).ItemID)
	}

	var seen []string
	query := map[string]string{"limit": "2"}
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("paging did not finish")
		}
		items, next := listItems(t, query)
		for _, item := range items {
			seen = append(seen, item.ItemID)
		}
		if next == nil {
			break
		}
		query = map[string]string{"limit": "2", "cursor": *next}
	}

	if len(seen) != len(created) {
		t.Fatalf("saw %d items, want %d", len(seen), len(created))
	}
	for index := range created {
		if seen[index] != created[len(created)-1-index] {
			t.Fatalf("order = %v, want newest first", seen)
		}
	}
}

// Limit applies before the isActive filter, so a page can be short while more remain.
// nextCursor, not the page size, is what says the list is finished.
func TestListItemsKeepsPagingPastDeletedItems(t *testing.T) {
	useFakeDB(t, newItemStore().fake(t))

	oldest := createItem(t, "keep me")
	for _, title := range []string{"a", "b"} {
		item := createItem(t, title)
		if _, _, err := handleDeleteItem(context.Background(), requestContext{
			UID: "uid-1", Params: map[string]string{"id": item.ItemID},
		}); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}

	items, next := listItems(t, map[string]string{"limit": "2"})
	if len(items) != 0 || next == nil {
		t.Fatalf("first page: %d items, cursor %v; want an empty page with a cursor", len(items), next)
	}

	items, next = listItems(t, map[string]string{"limit": "2", "cursor": *next})
	if len(items) != 1 || items[0].ItemID != oldest.ItemID || next != nil {
		t.Errorf("second page: %d items, cursor %v; want just the surviving item and no cursor", len(items), next)
	}
}

func TestListItemsRejects(t *testing.T) {
	foreign, _ := encodeCursor(map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: userPK("someone-else")},
		"SK": &types.AttributeValueMemberS{Value: itemSKPrefix + "x"},
	})
	otherList, _ := encodeCursor(map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: userPK("uid-1")},
		"SK": &types.AttributeValueMemberS{Value: profileSK},
	})

	cases := map[string]map[string]string{
		"limit zero":           {"limit": "0"},
		"limit too large":      {"limit": "101"},
		"limit not a number":   {"limit": "ten"},
		"cursor not base64":    {"cursor": "!!!"},
		"cursor not json":      {"cursor": "bm90IGpzb24"},
		"another user's":       {"cursor": foreign},
		"another collection's": {"cursor": otherList},
	}

	for name, query := range cases {
		t.Run(name, func(t *testing.T) {
			useFakeDB(t, newItemStore().fake(t))

			_, _, err := handleListItems(context.Background(), requestContext{UID: "uid-1", Query: query})
			if got := middleware.AsAPIError(err).Status; got != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", got, http.StatusBadRequest)
			}
		})
	}
}

func TestGetItem(t *testing.T) {
	useFakeDB(t, newItemStore().fake(t))
	created := createItem(t, "Buy milk")

	_, body, err := handleGetItem(context.Background(), requestContext{
		UID: "uid-1", Params: map[string]string{"id": created.ItemID},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body.(*Item).Title != "Buy milk" {
		t.Errorf("title = %q", body.(*Item).Title)
	}
}

// Missing, deleted, malformed and someone else's all read as the same 404, so the API
// never confirms that an id exists for another user.
func TestGetItemNotFound(t *testing.T) {
	useFakeDB(t, newItemStore().fake(t))
	created := createItem(t, "mine")
	deleted := createItem(t, "gone")
	if _, _, err := handleDeleteItem(context.Background(), requestContext{
		UID: "uid-1", Params: map[string]string{"id": deleted.ItemID},
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}

	cases := map[string]requestContext{
		"missing":           {UID: "uid-1", Params: map[string]string{"id": "0190a0b0-0000-7000-8000-000000000000"}},
		"deleted":           {UID: "uid-1", Params: map[string]string{"id": deleted.ItemID}},
		"not a uuid":        {UID: "uid-1", Params: map[string]string{"id": "nonsense"}},
		"someone else's id": {UID: "uid-2", Params: map[string]string{"id": created.ItemID}},
	}

	for name, rc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := handleGetItem(context.Background(), rc)
			if got := middleware.AsAPIError(err).Status; got != http.StatusNotFound {
				t.Errorf("status = %d, want %d", got, http.StatusNotFound)
			}
		})
	}
}

func TestUpdateItem(t *testing.T) {
	store := newItemStore()
	useFakeDB(t, store.fake(t))
	created := createItem(t, "Buy milk")

	_, body, err := handleUpdateItem(context.Background(), requestContext{
		UID: "uid-1", Params: map[string]string{"id": created.ItemID},
		Body: `{"done":true,"version":1}`,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	item := body.(*Item)
	if !item.Done || item.Title != "Buy milk" {
		t.Errorf("done = %v, title = %q; only done should change", item.Done, item.Title)
	}
	if item.Version != 2 {
		t.Errorf("version = %d, want 2", item.Version)
	}
	if store.items[itemSKPrefix+created.ItemID].Version != 2 {
		t.Error("the new version was not stored")
	}
}

// A client that sends the version it read is told when someone else got there first.
func TestUpdateItemRefusesAStaleVersion(t *testing.T) {
	useFakeDB(t, newItemStore().fake(t))
	created := createItem(t, "Buy milk")

	_, _, err := handleUpdateItem(context.Background(), requestContext{
		UID: "uid-1", Params: map[string]string{"id": created.ItemID},
		Body: `{"title":"Buy oat milk","version":7}`,
	})
	if got := middleware.AsAPIError(err).Status; got != http.StatusConflict {
		t.Errorf("status = %d, want %d", got, http.StatusConflict)
	}
}

// Even without a client version, an edit racing another between read and write fails
// rather than erasing it.
func TestUpdateItemLosesARaceCleanly(t *testing.T) {
	store := newItemStore()
	fake := store.fake(t)
	created := func() Item {
		useFakeDB(t, fake)
		return createItem(t, "Buy milk")
	}()

	read := fake.getItemFunc
	fake.getItemFunc = func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		output, err := read(input)
		// Someone else saves in the window between this read and the write.
		sk := itemSKPrefix + created.ItemID
		concurrent := store.items[sk]
		concurrent.Version++
		store.items[sk] = concurrent
		return output, err
	}

	_, _, err := handleUpdateItem(context.Background(), requestContext{
		UID: "uid-1", Params: map[string]string{"id": created.ItemID}, Body: `{"done":true}`,
	})
	if got := middleware.AsAPIError(err).Status; got != http.StatusConflict {
		t.Errorf("status = %d, want %d", got, http.StatusConflict)
	}
}

func TestUpdateItemRejects(t *testing.T) {
	useFakeDB(t, newItemStore().fake(t))
	created := createItem(t, "Buy milk")

	cases := map[string]struct {
		id         string
		body       string
		wantStatus int
	}{
		"nothing to change": {created.ItemID, `{}`, http.StatusBadRequest},
		"only a version":    {created.ItemID, `{"version":1}`, http.StatusBadRequest},
		"blank title":       {created.ItemID, `{"title":""}`, http.StatusBadRequest},
		"invalid json":      {created.ItemID, `{`, http.StatusBadRequest},
		"missing item":      {"0190a0b0-0000-7000-8000-000000000000", `{"done":true}`, http.StatusNotFound},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := handleUpdateItem(context.Background(), requestContext{
				UID: "uid-1", Params: map[string]string{"id": testCase.id}, Body: testCase.body,
			})
			if got := middleware.AsAPIError(err).Status; got != testCase.wantStatus {
				t.Errorf("status = %d, want %d", got, testCase.wantStatus)
			}
		})
	}
}

func TestDeleteItemIsSoft(t *testing.T) {
	store := newItemStore()
	useFakeDB(t, store.fake(t))
	created := createItem(t, "Buy milk")

	_, body, err := handleDeleteItem(context.Background(), requestContext{
		UID: "uid-1", Params: map[string]string{"id": created.ItemID},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body.(*Item).IsActive {
		t.Error("the returned item should be marked inactive")
	}

	stored, ok := store.items[itemSKPrefix+created.ItemID]
	if !ok || stored.IsActive {
		t.Error("the item should stay in the table, marked inactive")
	}

	_, _, err = handleDeleteItem(context.Background(), requestContext{
		UID: "uid-1", Params: map[string]string{"id": created.ItemID},
	})
	if got := middleware.AsAPIError(err).Status; got != http.StatusNotFound {
		t.Errorf("deleting twice: status = %d, want %d", got, http.StatusNotFound)
	}
}

func TestItemReadFailureIsA500(t *testing.T) {
	useFakeDB(t, &fakeDynamo{
		getItemFunc: func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			return nil, errors.New("throttled")
		},
	})

	_, _, err := handleGetItem(context.Background(), requestContext{
		UID: "uid-1", Params: map[string]string{"id": "0190a0b0-0000-7000-8000-000000000000"},
	})
	if got := middleware.AsAPIError(err).Status; got != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", got, http.StatusInternalServerError)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	key := map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: userPK("uid-1")},
		"SK": &types.AttributeValueMemberS{Value: itemSKPrefix + "abc"},
	}
	cursor, err := encodeCursor(key)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := decodeCursor(cursor, "uid-1", itemSKPrefix)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded["SK"].(*types.AttributeValueMemberS).Value != itemSKPrefix+"abc" {
		t.Errorf("decoded = %v", decoded)
	}
}
