package ddb_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/ddb"
	"github.com/Keita-0025/patto/apps/api/internal/matching"
	"github.com/Keita-0025/patto/apps/api/internal/room"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

type mockDDB struct {
	getItemFn      func(ctx context.Context, in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error)
	putItemFn      func(ctx context.Context, in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error)
	updateItemFn   func(ctx context.Context, in *dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error)
	deleteItemFn   func(ctx context.Context, in *dynamodb.DeleteItemInput) (*dynamodb.DeleteItemOutput, error)
	queryFn        func(ctx context.Context, in *dynamodb.QueryInput) (*dynamodb.QueryOutput, error)
	transactWriteF func(ctx context.Context, in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error)
}

func (m *mockDDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if m.getItemFn != nil {
		return m.getItemFn(ctx, in)
	}
	return &dynamodb.GetItemOutput{}, nil
}

func (m *mockDDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if m.putItemFn != nil {
		return m.putItemFn(ctx, in)
	}
	return &dynamodb.PutItemOutput{}, nil
}

func (m *mockDDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if m.updateItemFn != nil {
		return m.updateItemFn(ctx, in)
	}
	return &dynamodb.UpdateItemOutput{}, nil
}

func (m *mockDDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if m.deleteItemFn != nil {
		return m.deleteItemFn(ctx, in)
	}
	return &dynamodb.DeleteItemOutput{}, nil
}

func (m *mockDDB) Query(ctx context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if m.queryFn != nil {
		return m.queryFn(ctx, in)
	}
	return &dynamodb.QueryOutput{}, nil
}

func (m *mockDDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if m.transactWriteF != nil {
		return m.transactWriteF(ctx, in)
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func strVal(t *testing.T, m map[string]types.AttributeValue, k string) string {
	t.Helper()
	av, ok := m[k]
	if !ok {
		t.Fatalf("missing attribute %q", k)
	}
	s, ok := av.(*types.AttributeValueMemberS)
	if !ok {
		t.Fatalf("attribute %q is not S: %T", k, av)
	}
	return s.Value
}

func numVal(t *testing.T, m map[string]types.AttributeValue, k string) int64 {
	t.Helper()
	av, ok := m[k]
	if !ok {
		t.Fatalf("missing attribute %q", k)
	}
	n, ok := av.(*types.AttributeValueMemberN)
	if !ok {
		t.Fatalf("attribute %q is not N: %T", k, av)
	}
	v, err := strconv.ParseInt(n.Value, 10, 64)
	if err != nil {
		t.Fatalf("parse %q=%q: %v", k, n.Value, err)
	}
	return v
}

func TestNewStoreValidation(t *testing.T) {
	if _, err := ddb.NewStore(nil, "patto-dev-main"); !errors.Is(err, ddb.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil client, got %v", err)
	}
	if _, err := ddb.NewStore(&mockDDB{}, "ab"); !errors.Is(err, ddb.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for short table name, got %v", err)
	}
	if _, err := ddb.NewStore(&mockDDB{}, "bad table!"); !errors.Is(err, ddb.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid chars, got %v", err)
	}
}

func TestKeyFormatAndFixedWidthLexOrder(t *testing.T) {
	t1 := time.Date(2026, 5, 1, 12, 0, 0, 90000000, time.UTC)
	t2 := time.Date(2026, 5, 1, 12, 0, 0, 100000000, time.UTC)

	if got := ddb.ConnPK("c1"); got != "CONN#c1" {
		t.Fatalf("ConnPK = %q", got)
	}
	if got := ddb.RoomPK("r1"); got != "ROOM#r1" {
		t.Fatalf("RoomPK = %q", got)
	}
	if got := ddb.UserPK("u1"); got != "USER#u1" {
		t.Fatalf("UserPK = %q", got)
	}
	if got := ddb.BlockSK("u2"); got != "BLOCK#u2" {
		t.Fatalf("BlockSK = %q", got)
	}
	if got := ddb.ReportPK("u2"); got != "REPORT#u2" {
		t.Fatalf("ReportPK = %q", got)
	}

	sk1 := ddb.QueueSK(t1, "conn-a")
	sk2 := ddb.QueueSK(t2, "conn-b")
	if sk1 >= sk2 {
		t.Fatalf("expected %q < %q for chronological sort order", sk1, sk2)
	}
	if !strings.HasSuffix(sk1, "#conn-a") {
		t.Fatalf("unexpected QueueSK: %q", sk1)
	}
	rsk := ddb.ReportSK(t1, "rep-1")
	if !strings.HasSuffix(rsk, "#rep-1") {
		t.Fatalf("unexpected ReportSK: %q", rsk)
	}
}

func TestConnectionLifecycleAndTTLExpiry(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	var stored map[string]types.AttributeValue
	var lastDelete *dynamodb.DeleteItemInput
	var lastUpdate *dynamodb.UpdateItemInput
	failClear := false

	mock := &mockDDB{
		putItemFn: func(_ context.Context, in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error) {
			if aws.ToString(in.TableName) != "patto-dev-main" {
				t.Fatalf("table = %q", aws.ToString(in.TableName))
			}
			stored = in.Item
			return &dynamodb.PutItemOutput{}, nil
		},
		getItemFn: func(_ context.Context, in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if strVal(t, in.Key, ddb.AttrPK) != "CONN#conn-1" || strVal(t, in.Key, ddb.AttrSK) != ddb.ConnMetaSK {
				t.Fatalf("unexpected key: %#v", in.Key)
			}
			return &dynamodb.GetItemOutput{Item: stored}, nil
		},
		deleteItemFn: func(_ context.Context, in *dynamodb.DeleteItemInput) (*dynamodb.DeleteItemOutput, error) {
			lastDelete = in
			stored = nil
			return &dynamodb.DeleteItemOutput{}, nil
		},
		updateItemFn: func(_ context.Context, in *dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error) {
			lastUpdate = in
			if failClear {
				return nil, &types.ConditionalCheckFailedException{Message: aws.String("mismatch")}
			}
			delete(stored, "roomId")
			return &dynamodb.UpdateItemOutput{}, nil
		},
	}

	now := baseNow
	store, err := ddb.NewStore(mock, "patto-dev-main", ddb.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	conn, err := store.PutConnection(context.Background(), ddb.Connection{
		ConnectionID: "conn-1",
		UserID:       "user-1",
		RoomID:       "room-9",
	})
	if err != nil {
		t.Fatalf("PutConnection: %v", err)
	}

	wantTTL := baseNow.Add(2 * time.Hour).Unix()
	if conn.ExpiresAt != wantTTL || numVal(t, stored, ddb.AttrTTL) != wantTTL {
		t.Fatalf("conn ttl = %d, want %d", conn.ExpiresAt, wantTTL)
	}
	if strVal(t, stored, ddb.AttrPK) != "CONN#conn-1" || strVal(t, stored, ddb.AttrSK) != "META" {
		t.Fatalf("unexpected stored keys")
	}

	got, err := store.GetConnection(context.Background(), "conn-1")
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	if got.UserID != "user-1" || got.ConnectionID != "conn-1" || got.RoomID != "room-9" {
		t.Fatalf("unexpected connection: %+v", got)
	}

	if clearErr := store.ClearConnectionRoom(context.Background(), "conn-1", "room-9"); clearErr != nil {
		t.Fatalf("ClearConnectionRoom: %v", clearErr)
	}
	if !strings.Contains(aws.ToString(lastUpdate.ConditionExpression), "roomId = :roomId") {
		t.Fatalf("unexpected ClearConnectionRoom condition: %q", aws.ToString(lastUpdate.ConditionExpression))
	}

	failClear = true
	if clearErr := store.ClearConnectionRoom(context.Background(), "conn-1", "room-9"); !errors.Is(clearErr, ddb.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on conditional failure, got %v", clearErr)
	}

	now = baseNow.Add(2*time.Hour + time.Second)
	if _, getErr := store.GetConnection(context.Background(), "conn-1"); !errors.Is(getErr, ddb.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for expired connection, got %v", getErr)
	}

	if delErr := store.DeleteConnection(context.Background(), "conn-1"); delErr != nil {
		t.Fatalf("DeleteConnection: %v", delErr)
	}
	if lastDelete == nil || strVal(t, lastDelete.Key, ddb.AttrPK) != "CONN#conn-1" || strVal(t, lastDelete.Key, ddb.AttrSK) != "META" {
		t.Fatalf("unexpected DeleteConnection key: %+v", lastDelete)
	}

	if _, badErr := store.PutConnection(context.Background(), ddb.Connection{ConnectionID: "bad#id", UserID: "user-1"}); !errors.Is(badErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for delimiter injection, got %v", badErr)
	}
	if _, badErr := store.PutConnection(context.Background(), ddb.Connection{ConnectionID: "bad id", UserID: "user-1"}); !errors.Is(badErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for embedded space, got %v", badErr)
	}
}

func TestRandomQueueEnqueueDequeueAndPagination(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	var capturedPut *dynamodb.PutItemInput
	var capturedDelete *dynamodb.DeleteItemInput
	var queryInputs []*dynamodb.QueryInput
	dupPut := false

	expiredItem := map[string]types.AttributeValue{
		ddb.AttrPK:     &types.AttributeValueMemberS{Value: ddb.QueueRandomPK},
		ddb.AttrSK:     &types.AttributeValueMemberS{Value: ddb.QueueSK(baseNow.Add(-11*time.Minute), "conn-expired")},
		"connectionId": &types.AttributeValueMemberS{Value: "conn-expired"},
		"userId":       &types.AttributeValueMemberS{Value: "user-expired"},
		"nickname":     &types.AttributeValueMemberS{Value: "old"},
		"joinedAt":     &types.AttributeValueMemberS{Value: baseNow.Add(-11 * time.Minute).Format("2006-01-02T15:04:05.000000000Z")},
		ddb.AttrTTL:    &types.AttributeValueMemberN{Value: strconv.FormatInt(baseNow.Add(-time.Minute).Unix(), 10)},
	}
	activeItem2 := map[string]types.AttributeValue{
		ddb.AttrPK:     &types.AttributeValueMemberS{Value: ddb.QueueRandomPK},
		ddb.AttrSK:     &types.AttributeValueMemberS{Value: ddb.QueueSK(baseNow.Add(-time.Second), "conn-q2")},
		"connectionId": &types.AttributeValueMemberS{Value: "conn-q2"},
		"userId":       &types.AttributeValueMemberS{Value: "user-q2"},
		"nickname":     &types.AttributeValueMemberS{Value: "Bob"},
		"joinedAt":     &types.AttributeValueMemberS{Value: baseNow.Add(-time.Second).Format("2006-01-02T15:04:05.000000000Z")},
		ddb.AttrTTL:    &types.AttributeValueMemberN{Value: strconv.FormatInt(baseNow.Add(9*time.Minute).Unix(), 10)},
	}

	mock := &mockDDB{
		putItemFn: func(_ context.Context, in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error) {
			if dupPut {
				return nil, &types.ConditionalCheckFailedException{Message: aws.String("exists")}
			}
			capturedPut = in
			return &dynamodb.PutItemOutput{}, nil
		},
		deleteItemFn: func(_ context.Context, in *dynamodb.DeleteItemInput) (*dynamodb.DeleteItemOutput, error) {
			capturedDelete = in
			return &dynamodb.DeleteItemOutput{}, nil
		},
		queryFn: func(_ context.Context, in *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			queryInputs = append(queryInputs, in)
			if len(in.ExclusiveStartKey) == 0 {
				return &dynamodb.QueryOutput{
					Items: []map[string]types.AttributeValue{expiredItem},
					LastEvaluatedKey: map[string]types.AttributeValue{
						ddb.AttrPK: &types.AttributeValueMemberS{Value: ddb.QueueRandomPK},
						ddb.AttrSK: &types.AttributeValueMemberS{Value: "page-cursor-1"},
					},
				}, nil
			}
			return &dynamodb.QueryOutput{
				Items: []map[string]types.AttributeValue{capturedPut.Item, activeItem2},
			}, nil
		},
	}

	store, err := ddb.NewStore(mock, "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	if _, expErr := store.EnqueueRandom(context.Background(), ddb.QueueEntry{
		ConnectionID: "conn-old",
		UserID:       "user-old",
		JoinedAt:     baseNow.Add(-11 * time.Minute),
	}); !errors.Is(expErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for already-expired JoinedAt, got %v", expErr)
	}

	entry, err := store.EnqueueRandom(context.Background(), ddb.QueueEntry{
		ConnectionID: "conn-q1",
		UserID:       "user-q1",
		Nickname:     "  ",
	})
	if err != nil {
		t.Fatalf("EnqueueRandom: %v", err)
	}

	wantTTL := baseNow.Add(10 * time.Minute).Unix()
	if entry.ExpiresAt != wantTTL || numVal(t, capturedPut.Item, ddb.AttrTTL) != wantTTL {
		t.Fatalf("queue ttl = %d, want %d", entry.ExpiresAt, wantTTL)
	}
	if entry.Nickname != matching.DefaultNickname {
		t.Fatalf("nickname = %q, want %q", entry.Nickname, matching.DefaultNickname)
	}
	if strVal(t, capturedPut.Item, ddb.AttrPK) != "QUEUE#RANDOM" {
		t.Fatalf("PK = %q", strVal(t, capturedPut.Item, ddb.AttrPK))
	}
	if aws.ToString(capturedPut.ConditionExpression) != "attribute_not_exists(PK) AND attribute_not_exists(SK)" {
		t.Fatalf("ConditionExpression = %q", aws.ToString(capturedPut.ConditionExpression))
	}

	dupPut = true
	if _, dupErr := store.EnqueueRandom(context.Background(), ddb.QueueEntry{ConnectionID: "conn-q1", UserID: "user-q1"}); !errors.Is(dupErr, ddb.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on duplicate queue item, got %v", dupErr)
	}

	list, err := store.ListRandomQueue(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListRandomQueue: %v", err)
	}
	if len(queryInputs) != 2 {
		t.Fatalf("expected 2 paginated queries, got %d", len(queryInputs))
	}
	if aws.ToString(queryInputs[0].KeyConditionExpression) != "PK = :pk AND SK >= :minSK" {
		t.Fatalf("unexpected KeyConditionExpression: %q", aws.ToString(queryInputs[0].KeyConditionExpression))
	}
	if aws.ToString(queryInputs[0].FilterExpression) != "#ttl > :now" || !aws.ToBool(queryInputs[0].ScanIndexForward) {
		t.Fatalf("unexpected query params")
	}
	if len(list) != 1 || list[0].ConnectionID != "conn-q1" {
		t.Fatalf("expected paginated & limit-truncated [conn-q1], got %+v", list)
	}

	if deqErr := store.DequeueRandom(context.Background(), time.Time{}, "conn-q1"); !errors.Is(deqErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for zero joinedAt, got %v", deqErr)
	}
	if deqErr := store.DequeueRandom(context.Background(), entry.JoinedAt, "conn-q1"); deqErr != nil {
		t.Fatalf("DequeueRandom: %v", deqErr)
	}
	if capturedDelete == nil || strVal(t, capturedDelete.Key, ddb.AttrSK) != ddb.QueueSK(entry.JoinedAt, "conn-q1") {
		t.Fatalf("unexpected DequeueRandom key: %+v", capturedDelete)
	}
}

func TestCommitMatchTransactionStructureAndConflict(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)
	joinedA := baseNow.Add(-30 * time.Second)
	joinedB := baseNow.Add(-10 * time.Second)

	var capturedTx *dynamodb.TransactWriteItemsInput
	mock := &mockDDB{
		transactWriteF: func(_ context.Context, in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			capturedTx = in
			return &dynamodb.TransactWriteItemsOutput{}, nil
		},
	}

	store, err := ddb.NewStore(mock, "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	rec, err := store.CommitMatch(context.Background(), ddb.MatchCommitInput{
		RoomID: "room-42",
		Waiting: ddb.QueueEntry{
			ConnectionID: "conn-a",
			UserID:       "user-a",
			Nickname:     "Alice",
			JoinedAt:     joinedA,
		},
		Peer: ddb.QueueEntry{
			ConnectionID: "conn-b",
			UserID:       "user-b",
			Nickname:     "Bob",
			JoinedAt:     joinedB,
		},
	})
	if err != nil {
		t.Fatalf("CommitMatch: %v", err)
	}

	if rec.RoomID != "room-42" || rec.State != room.StateActive {
		t.Fatalf("unexpected room record: %+v", rec)
	}
	wantRoomTTL := baseNow.Add(6 * time.Hour).Unix()
	if rec.ExpiresAt != wantRoomTTL {
		t.Fatalf("room ttl = %d, want %d", rec.ExpiresAt, wantRoomTTL)
	}

	if capturedTx == nil || len(capturedTx.TransactItems) != 5 {
		t.Fatalf("expected 5 TransactItems (2 queue deletes + 1 room put + 2 conn updates), got %d", len(capturedTx.TransactItems))
	}

	delA := capturedTx.TransactItems[0].Delete
	if delA == nil || strVal(t, delA.Key, ddb.AttrPK) != "QUEUE#RANDOM" || strVal(t, delA.Key, ddb.AttrSK) != ddb.QueueSK(joinedA, "conn-a") {
		t.Fatalf("unexpected queue delete A: %+v", delA)
	}
	if !strings.Contains(aws.ToString(delA.ConditionExpression), "attribute_exists(PK)") ||
		!strings.Contains(aws.ToString(delA.ConditionExpression), "#ttl > :now") {
		t.Fatalf("unexpected queue delete condition: %q", aws.ToString(delA.ConditionExpression))
	}

	delB := capturedTx.TransactItems[1].Delete
	if delB == nil || strVal(t, delB.Key, ddb.AttrSK) != ddb.QueueSK(joinedB, "conn-b") {
		t.Fatalf("unexpected queue delete B: %+v", delB)
	}

	putRoom := capturedTx.TransactItems[2].Put
	if putRoom == nil || strVal(t, putRoom.Item, ddb.AttrPK) != "ROOM#room-42" || strVal(t, putRoom.Item, ddb.AttrSK) != "META" {
		t.Fatalf("unexpected room put: %+v", putRoom)
	}
	if numVal(t, putRoom.Item, ddb.AttrTTL) != wantRoomTTL {
		t.Fatalf("room item ttl mismatch")
	}
	if aws.ToString(putRoom.ConditionExpression) != "attribute_not_exists(PK) AND attribute_not_exists(SK)" {
		t.Fatalf("unexpected room put condition: %q", aws.ToString(putRoom.ConditionExpression))
	}

	for idx, wantConn := range []string{"conn-a", "conn-b"} {
		upd := capturedTx.TransactItems[3+idx].Update
		if upd == nil || strVal(t, upd.Key, ddb.AttrPK) != "CONN#"+wantConn || strVal(t, upd.Key, ddb.AttrSK) != "META" {
			t.Fatalf("unexpected conn update[%d]: %+v", idx, upd)
		}
		cond := aws.ToString(upd.ConditionExpression)
		if !strings.Contains(cond, "attribute_exists(PK)") || !strings.Contains(cond, "attribute_not_exists(roomId)") {
			t.Fatalf("conn update missing double-match guard: %q", cond)
		}
		if strVal(t, upd.ExpressionAttributeValues, ":roomId") != "room-42" {
			t.Fatalf("conn update roomId mismatch")
		}
	}

	t.Run("arriving peer without queue item uses 4 transact items", func(t *testing.T) {
		capturedTx = nil
		_, err := store.CommitMatch(context.Background(), ddb.MatchCommitInput{
			RoomID: "room-43",
			Waiting: ddb.QueueEntry{
				ConnectionID: "conn-a",
				UserID:       "user-a",
				JoinedAt:     joinedA,
			},
			Peer: ddb.QueueEntry{
				ConnectionID: "conn-b",
				UserID:       "user-b",
			},
		})
		if err != nil {
			t.Fatalf("CommitMatch: %v", err)
		}
		if len(capturedTx.TransactItems) != 4 {
			t.Fatalf("expected 4 transact items, got %d", len(capturedTx.TransactItems))
		}
	})

	t.Run("ConditionalCheckFailed maps to ErrMatchConflict", func(t *testing.T) {
		conflictStore, err := ddb.NewStore(&mockDDB{
			transactWriteF: func(_ context.Context, _ *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
				return nil, &types.TransactionCanceledException{
					Message: aws.String("Transaction cancelled"),
					CancellationReasons: []types.CancellationReason{
						{Code: aws.String("ConditionalCheckFailed")},
					},
				}
			},
		}, "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		_, err = conflictStore.CommitMatch(context.Background(), ddb.MatchCommitInput{
			RoomID:  "room-44",
			Waiting: ddb.QueueEntry{ConnectionID: "conn-a", UserID: "user-a", JoinedAt: joinedA},
			Peer:    ddb.QueueEntry{ConnectionID: "conn-b", UserID: "user-b"},
		})
		if !errors.Is(err, ddb.ErrMatchConflict) {
			t.Fatalf("expected ErrMatchConflict, got %v", err)
		}
	})

	t.Run("ProvisionedThroughputExceeded does not map to ErrMatchConflict", func(t *testing.T) {
		throttledStore, err := ddb.NewStore(&mockDDB{
			transactWriteF: func(_ context.Context, _ *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
				return nil, &types.TransactionCanceledException{
					Message: aws.String("Transaction cancelled"),
					CancellationReasons: []types.CancellationReason{
						{Code: aws.String("ProvisionedThroughputExceeded")},
					},
				}
			},
		}, "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		_, err = throttledStore.CommitMatch(context.Background(), ddb.MatchCommitInput{
			RoomID:  "room-44b",
			Waiting: ddb.QueueEntry{ConnectionID: "conn-a", UserID: "user-a", JoinedAt: joinedA},
			Peer:    ddb.QueueEntry{ConnectionID: "conn-b", UserID: "user-b"},
		})
		if err == nil || errors.Is(err, ddb.ErrMatchConflict) {
			t.Fatalf("throughput error should not map to ErrMatchConflict, got %v", err)
		}
	})

	t.Run("rejects self-match and duplicate connection", func(t *testing.T) {
		_, err := store.CommitMatch(context.Background(), ddb.MatchCommitInput{
			RoomID:  "room-45",
			Waiting: ddb.QueueEntry{ConnectionID: "conn-a", UserID: "same-user", JoinedAt: joinedA},
			Peer:    ddb.QueueEntry{ConnectionID: "conn-b", UserID: "same-user"},
		})
		if !errors.Is(err, ddb.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for self-match, got %v", err)
		}
		_, err = store.CommitMatch(context.Background(), ddb.MatchCommitInput{
			RoomID:  "room-46",
			Waiting: ddb.QueueEntry{ConnectionID: "same-conn", UserID: "user-a", JoinedAt: joinedA},
			Peer:    ddb.QueueEntry{ConnectionID: "same-conn", UserID: "user-b"},
		})
		if !errors.Is(err, ddb.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for duplicate conn, got %v", err)
		}
	})
}

func TestGetRoomAndCloseRoom(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 14, 0, 0, 0, time.UTC)
	now := baseNow
	roomItem := map[string]types.AttributeValue{
		ddb.AttrPK:      &types.AttributeValueMemberS{Value: "ROOM#room-1"},
		ddb.AttrSK:      &types.AttributeValueMemberS{Value: "META"},
		"roomId":        &types.AttributeValueMemberS{Value: "room-1"},
		"state":         &types.AttributeValueMemberS{Value: string(room.StateActive)},
		"userA":         &types.AttributeValueMemberS{Value: "user-a"},
		"userB":         &types.AttributeValueMemberS{Value: "user-b"},
		"connA":         &types.AttributeValueMemberS{Value: "conn-a"},
		"connB":         &types.AttributeValueMemberS{Value: "conn-b"},
		"userANickname": &types.AttributeValueMemberS{Value: "Alice"},
		"userBNickname": &types.AttributeValueMemberS{Value: "Bob"},
		"createdAt":     &types.AttributeValueMemberS{Value: baseNow.Format("2006-01-02T15:04:05.000000000Z")},
		ddb.AttrTTL:     &types.AttributeValueMemberN{Value: strconv.FormatInt(baseNow.Add(6*time.Hour).Unix(), 10)},
	}

	var closeInput *dynamodb.UpdateItemInput
	failClose := false

	mock := &mockDDB{
		getItemFn: func(_ context.Context, in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if strVal(t, in.Key, ddb.AttrPK) == "ROOM#room-1" {
				return &dynamodb.GetItemOutput{Item: roomItem}, nil
			}
			return &dynamodb.GetItemOutput{}, nil
		},
		updateItemFn: func(_ context.Context, in *dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error) {
			closeInput = in
			if failClose {
				return nil, &types.ConditionalCheckFailedException{Message: aws.String("already closed or expired")}
			}
			return &dynamodb.UpdateItemOutput{}, nil
		},
	}

	store, err := ddb.NewStore(mock, "patto-dev-main", ddb.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	got, err := store.GetRoom(context.Background(), "room-1")
	if err != nil {
		t.Fatalf("GetRoom: %v", err)
	}
	if got.RoomID != "room-1" || got.State != room.StateActive || got.UserA != "user-a" || got.UserB != "user-b" {
		t.Fatalf("unexpected room: %+v", got)
	}

	if _, missErr := store.GetRoom(context.Background(), "room-missing"); !errors.Is(missErr, ddb.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing room, got %v", missErr)
	}

	if closeErr := store.CloseRoom(context.Background(), "room-1"); closeErr != nil {
		t.Fatalf("CloseRoom: %v", closeErr)
	}
	cond := aws.ToString(closeInput.ConditionExpression)
	if !strings.Contains(cond, "#state = :active") || !strings.Contains(cond, "#ttl > :now") {
		t.Fatalf("CloseRoom missing active/ttl condition: %q", cond)
	}

	failClose = true
	if closeErr := store.CloseRoom(context.Background(), "room-1"); !errors.Is(closeErr, ddb.ErrRoomAlreadyClosed) {
		t.Fatalf("expected ErrRoomAlreadyClosed, got %v", closeErr)
	}

	now = baseNow.Add(6*time.Hour + time.Second)
	if _, expErr := store.GetRoom(context.Background(), "room-1"); !errors.Is(expErr, ddb.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for expired room, got %v", expErr)
	}
}

func TestUserProfileAuthSubAndBanLifecycle(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	now := baseNow
	var stored map[string]types.AttributeValue
	var lastUpdate *dynamodb.UpdateItemInput

	mock := &mockDDB{
		putItemFn: func(_ context.Context, in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error) {
			stored = in.Item
			return &dynamodb.PutItemOutput{}, nil
		},
		getItemFn: func(_ context.Context, in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if strVal(t, in.Key, ddb.AttrPK) != "USER#user-1" || strVal(t, in.Key, ddb.AttrSK) != "PROFILE" {
				return &dynamodb.GetItemOutput{}, nil
			}
			return &dynamodb.GetItemOutput{Item: stored}, nil
		},
		updateItemFn: func(_ context.Context, in *dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error) {
			lastUpdate = in
			stored["banned"] = in.ExpressionAttributeValues[":banned"]
			stored["banReason"] = in.ExpressionAttributeValues[":banReason"]
			if exp, ok := in.ExpressionAttributeValues[":banExpiresAt"]; ok {
				stored["banExpiresAt"] = exp
			} else {
				delete(stored, "banExpiresAt")
			}
			return &dynamodb.UpdateItemOutput{}, nil
		},
	}

	store, err := ddb.NewStore(mock, "patto-dev-main", ddb.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	bannedMissing, err := store.IsUserBanned(context.Background(), "unknown-user")
	if err != nil || bannedMissing {
		t.Fatalf("expected unknown user not banned, got banned=%v err=%v", bannedMissing, err)
	}

	zeroTime := time.Time{}
	if _, zeroErr := store.PutUserProfile(context.Background(), ddb.UserProfile{
		UserID:       "user-1",
		Banned:       true,
		BanExpiresAt: &zeroTime,
	}); !errors.Is(zeroErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for zero BanExpiresAt, got %v", zeroErr)
	}

	_, err = store.PutUserProfile(context.Background(), ddb.UserProfile{
		UserID:  "user-1",
		AuthSub: "oidc|future-sub-123",
		Banned:  false,
	})
	if err != nil {
		t.Fatalf("PutUserProfile: %v", err)
	}
	if strVal(t, stored, "authSub") != "oidc|future-sub-123" {
		t.Fatalf("authSub not stored")
	}

	banned, err := store.IsUserBanned(context.Background(), "user-1")
	if err != nil || banned {
		t.Fatalf("expected not banned, got banned=%v err=%v", banned, err)
	}

	if banErr := store.BanUser(context.Background(), "user-1", "   ", nil); !errors.Is(banErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty ban reason, got %v", banErr)
	}
	pastExp := baseNow.Add(-time.Minute)
	if banErr := store.BanUser(context.Background(), "user-1", "spam", &pastExp); !errors.Is(banErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for past ban expiry, got %v", banErr)
	}
	if banErr := store.BanUser(context.Background(), "user-1", "spam", &baseNow); !errors.Is(banErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for current-time ban expiry, got %v", banErr)
	}

	exp := baseNow.Add(1 * time.Hour)
	if banErr := store.BanUser(context.Background(), "user-1", "spam", &exp); banErr != nil {
		t.Fatalf("BanUser: %v", banErr)
	}
	if strVal(t, lastUpdate.Key, ddb.AttrPK) != "USER#user-1" || strVal(t, lastUpdate.Key, ddb.AttrSK) != "PROFILE" {
		t.Fatalf("unexpected ban update key")
	}

	banned, err = store.IsUserBanned(context.Background(), "user-1")
	if err != nil || !banned {
		t.Fatalf("expected banned before expiry, got banned=%v err=%v", banned, err)
	}

	now = baseNow.Add(2 * time.Hour)
	banned, err = store.IsUserBanned(context.Background(), "user-1")
	if err != nil || banned {
		t.Fatalf("expected unbanned after expiry, got banned=%v err=%v", banned, err)
	}

	if banErr := store.BanUser(context.Background(), "user-1", "severe", nil); banErr != nil {
		t.Fatalf("permanent BanUser: %v", banErr)
	}
	if !strings.Contains(aws.ToString(lastUpdate.UpdateExpression), "REMOVE banExpiresAt") {
		t.Fatalf("expected permanent ban to remove banExpiresAt: %q", aws.ToString(lastUpdate.UpdateExpression))
	}
	banned, err = store.IsUserBanned(context.Background(), "user-1")
	if err != nil || !banned {
		t.Fatalf("expected permanently banned, got banned=%v err=%v", banned, err)
	}
}

func TestBlockAndReportOperations(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 13, 0, 0, 0, time.UTC)
	items := map[string]map[string]types.AttributeValue{}

	keyOf := func(m map[string]types.AttributeValue) string {
		return strVal(t, m, ddb.AttrPK) + "|" + strVal(t, m, ddb.AttrSK)
	}

	mock := &mockDDB{
		putItemFn: func(_ context.Context, in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error) {
			k := keyOf(in.Item)
			if aws.ToString(in.ConditionExpression) == "attribute_not_exists(PK) AND attribute_not_exists(SK)" {
				if _, exists := items[k]; exists {
					return nil, &types.ConditionalCheckFailedException{Message: aws.String("duplicate")}
				}
			}
			items[k] = in.Item
			return &dynamodb.PutItemOutput{}, nil
		},
		getItemFn: func(_ context.Context, in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			return &dynamodb.GetItemOutput{Item: items[keyOf(in.Key)]}, nil
		},
		queryFn: func(_ context.Context, in *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			pk := strVal(t, in.ExpressionAttributeValues, ":pk")
			var matched []map[string]types.AttributeValue
			for _, item := range items {
				if strVal(t, item, ddb.AttrPK) == pk {
					matched = append(matched, item)
				}
			}
			return &dynamodb.QueryOutput{Items: matched}, nil
		},
	}

	store, err := ddb.NewStore(mock, "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	if _, blockErr := store.IsBlocked(context.Background(), "user-a", "user-a"); !errors.Is(blockErr, ddb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for same user in IsBlocked, got %v", blockErr)
	}
	unblocked, err := store.IsBlocked(context.Background(), "user-a", "user-b")
	if err != nil || unblocked {
		t.Fatalf("expected not blocked initially, got blocked=%v err=%v", unblocked, err)
	}

	if _, blockErr := store.PutBlock(context.Background(), "user-a", "user-a"); !errors.Is(blockErr, safety.ErrSelfBlock) {
		t.Fatalf("expected ErrSelfBlock, got %v", blockErr)
	}

	if _, blockErr := store.PutBlock(context.Background(), "user-a", "user-b"); blockErr != nil {
		t.Fatalf("PutBlock: %v", blockErr)
	}
	if _, ok := items["USER#user-a|BLOCK#user-b"]; !ok {
		t.Fatalf("block item stored under unexpected key: %#v", items)
	}

	blocked, err := store.IsBlocked(context.Background(), "user-b", "user-a")
	if err != nil || !blocked {
		t.Fatalf("expected bidirectional IsBlocked=true, got blocked=%v err=%v", blocked, err)
	}

	blocks, err := store.ListBlocks(context.Background(), "user-a")
	if err != nil || len(blocks) != 1 || blocks[0].BlockedID != "user-b" {
		t.Fatalf("unexpected ListBlocks: %+v err=%v", blocks, err)
	}

	if _, repErr := store.PutReport(context.Background(), "user-a", "user-a", "room-1", "abuse"); !errors.Is(repErr, safety.ErrSelfReport) {
		t.Fatalf("expected ErrSelfReport, got %v", repErr)
	}
	if _, repErr := store.PutReport(context.Background(), "user-a", "user-b", "room-1", "   "); !errors.Is(repErr, safety.ErrEmptyReportReason) {
		t.Fatalf("expected ErrEmptyReportReason, got %v", repErr)
	}

	rep, err := store.PutReport(context.Background(), "user-a", "user-b", "room-1", "harassment")
	if err != nil {
		t.Fatalf("PutReport: %v", err)
	}
	wantReportKey := "REPORT#user-b|" + ddb.ReportSK(rep.CreatedAt, "user-a")
	if _, ok := items[wantReportKey]; !ok {
		t.Fatalf("report item missing at %q", wantReportKey)
	}
	if _, dupRepErr := store.PutReport(context.Background(), "user-a", "user-b", "room-1", "harassment"); !errors.Is(dupRepErr, ddb.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists for duplicate report key, got %v", dupRepErr)
	}

	reports, err := store.ListReports(context.Background(), "user-b", 5)
	if err != nil || len(reports) != 1 || reports[0].Reason != "harassment" {
		t.Fatalf("unexpected ListReports: %+v err=%v", reports, err)
	}
}

func TestListOperationsPaginationLimitExceeded(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 15, 0, 0, 0, time.UTC)
	ts := baseNow.Format("2006-01-02T15:04:05.000000000Z")
	validTTL := strconv.FormatInt(baseNow.Add(5*time.Minute).Unix(), 10)

	newPagedMock := func(totalPages int, makeItem func(page int) map[string]types.AttributeValue) *mockDDB {
		page := 0
		return &mockDDB{
			queryFn: func(_ context.Context, _ *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
				page++
				out := &dynamodb.QueryOutput{
					Items: []map[string]types.AttributeValue{makeItem(page)},
				}
				if page < totalPages {
					out.LastEvaluatedKey = map[string]types.AttributeValue{
						ddb.AttrPK: &types.AttributeValueMemberS{Value: "cursor"},
						ddb.AttrSK: &types.AttributeValueMemberS{Value: strconv.Itoa(page)},
					}
				}
				return out, nil
			},
		}
	}

	makeQueueItem := func(p int) map[string]types.AttributeValue {
		return map[string]types.AttributeValue{
			ddb.AttrPK:     &types.AttributeValueMemberS{Value: ddb.QueueRandomPK},
			ddb.AttrSK:     &types.AttributeValueMemberS{Value: ts + "#conn-" + strconv.Itoa(p)},
			"connectionId": &types.AttributeValueMemberS{Value: "conn-" + strconv.Itoa(p)},
			"userId":       &types.AttributeValueMemberS{Value: "user-" + strconv.Itoa(p)},
			"nickname":     &types.AttributeValueMemberS{Value: "nick"},
			"joinedAt":     &types.AttributeValueMemberS{Value: ts},
			ddb.AttrTTL:    &types.AttributeValueMemberN{Value: validTTL},
		}
	}
	makeBlockItem := func(p int) map[string]types.AttributeValue {
		return map[string]types.AttributeValue{
			ddb.AttrPK:  &types.AttributeValueMemberS{Value: ddb.UserPK("user-a")},
			ddb.AttrSK:  &types.AttributeValueMemberS{Value: ddb.BlockSK("target-" + strconv.Itoa(p))},
			"blockerId": &types.AttributeValueMemberS{Value: "user-a"},
			"blockedId": &types.AttributeValueMemberS{Value: "target-" + strconv.Itoa(p)},
			"createdAt": &types.AttributeValueMemberS{Value: ts},
		}
	}
	makeReportItem := func(p int) map[string]types.AttributeValue {
		return map[string]types.AttributeValue{
			ddb.AttrPK:   &types.AttributeValueMemberS{Value: ddb.ReportPK("user-b")},
			ddb.AttrSK:   &types.AttributeValueMemberS{Value: ts + "#rep-" + strconv.Itoa(p)},
			"reporterId": &types.AttributeValueMemberS{Value: "rep-" + strconv.Itoa(p)},
			"targetId":   &types.AttributeValueMemberS{Value: "user-b"},
			"roomId":     &types.AttributeValueMemberS{Value: "room-1"},
			"reason":     &types.AttributeValueMemberS{Value: "spam"},
			"createdAt":  &types.AttributeValueMemberS{Value: ts},
		}
	}

	t.Run("101 pages returns ErrPaginationLimitExceeded across all list methods", func(t *testing.T) {
		qStore, err := ddb.NewStore(newPagedMock(101, makeQueueItem), "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if entries, qErr := qStore.ListRandomQueue(context.Background(), 0); !errors.Is(qErr, ddb.ErrPaginationLimitExceeded) || entries != nil {
			t.Fatalf("ListRandomQueue got entries=%d err=%v, want nil and ErrPaginationLimitExceeded", len(entries), qErr)
		}

		bStore, err := ddb.NewStore(newPagedMock(101, makeBlockItem), "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if blocks, bErr := bStore.ListBlocks(context.Background(), "user-a"); !errors.Is(bErr, ddb.ErrPaginationLimitExceeded) || blocks != nil {
			t.Fatalf("ListBlocks got blocks=%d err=%v, want nil and ErrPaginationLimitExceeded", len(blocks), bErr)
		}

		rStore, err := ddb.NewStore(newPagedMock(101, makeReportItem), "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if reports, rErr := rStore.ListReports(context.Background(), "user-b", 0); !errors.Is(rErr, ddb.ErrPaginationLimitExceeded) || reports != nil {
			t.Fatalf("ListReports got reports=%d err=%v, want nil and ErrPaginationLimitExceeded", len(reports), rErr)
		}
	})

	t.Run("100 complete pages or reaching limit on page 100 succeeds", func(t *testing.T) {
		qStore, err := ddb.NewStore(newPagedMock(100, makeQueueItem), "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		entries, err := qStore.ListRandomQueue(context.Background(), 0)
		if err != nil || len(entries) != 100 {
			t.Fatalf("expected 100 entries on complete 100 pages, got len=%d err=%v", len(entries), err)
		}

		qLimitStore, err := ddb.NewStore(newPagedMock(101, makeQueueItem), "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		limited, err := qLimitStore.ListRandomQueue(context.Background(), 100)
		if err != nil || len(limited) != 100 {
			t.Fatalf("expected 100 entries when limit reached on page 100, got len=%d err=%v", len(limited), err)
		}

		rLimitStore, err := ddb.NewStore(newPagedMock(101, makeReportItem), "patto-dev-main", ddb.WithClock(func() time.Time { return baseNow }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		limitedReports, err := rLimitStore.ListReports(context.Background(), "user-b", 100)
		if err != nil || len(limitedReports) != 100 {
			t.Fatalf("expected 100 reports when limit reached on page 100, got len=%d err=%v", len(limitedReports), err)
		}
	})
}
