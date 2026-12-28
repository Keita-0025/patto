package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/ddb"
	"github.com/Keita-0025/patto/apps/api/internal/call"
	"github.com/Keita-0025/patto/apps/api/internal/matching"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

const (
	roomCallSK         = "CALL"
	fixedUTCTimeFormat = "2006-01-02T15:04:05.000000000Z"
)

var (
	ErrCallStateConflict = errors.New("lambda: call state conflict")
	ErrConnectionNotIdle = errors.New("lambda: connection is missing or already in room")
)

type LambdaStore interface {
	PutConnection(ctx context.Context, conn ddb.Connection) (ddb.Connection, error)
	GetConnection(ctx context.Context, connectionID string) (ddb.Connection, error)
	DeleteConnection(ctx context.Context, connectionID string) (ddb.Connection, bool, error)
	ClearConnectionRoom(ctx context.Context, connectionID string, expectedRoomID string) error

	IsUserBanned(ctx context.Context, userID string) (bool, error)
	EnsureUserProfile(ctx context.Context, userID string) error

	EnqueueRandomIfIdle(ctx context.Context, entry ddb.QueueEntry) (ddb.QueueEntry, error)
	DequeueRandom(ctx context.Context, joinedAt time.Time, connectionID string) error
	DequeueRandomIfPresent(ctx context.Context, joinedAt time.Time, connectionID string) (bool, error)
	ListRandomQueue(ctx context.Context, limit int32) ([]ddb.QueueEntry, error)
	CommitMatch(ctx context.Context, in ddb.MatchCommitInput) (ddb.RoomRecord, error)

	GetRoom(ctx context.Context, roomID string) (ddb.RoomRecord, error)
	CloseRoom(ctx context.Context, roomID string) error

	IsBlocked(ctx context.Context, userA string, userB string) (bool, error)
	PutBlock(ctx context.Context, blockerID string, targetUserID string) (safety.BlockRecord, error)
	PutReport(ctx context.Context, reporterID string, targetUserID string, roomID string, reason string) (safety.ReportRecord, error)

	GetCallSession(ctx context.Context, roomID string) (call.Session, error)
	SaveCallSession(ctx context.Context, roomID string, expected call.Session, next call.Session) error
}

type ddbLambdaStore struct {
	store     *ddb.Store
	client    ddb.API
	tableName string
	nowFn     func() time.Time
}

func newDDBLambdaStore(store *ddb.Store, client ddb.API, clock func() time.Time) (*ddbLambdaStore, error) {
	if store == nil || client == nil || store.TableName() == "" {
		return nil, fmt.Errorf("%w: ddb store and client are required", ErrInvalidConfig)
	}
	if clock == nil {
		clock = time.Now
	}
	return &ddbLambdaStore{
		store:     store,
		client:    client,
		tableName: store.TableName(),
		nowFn:     clock,
	}, nil
}

func (s *ddbLambdaStore) now() time.Time {
	return s.nowFn().UTC()
}

func (s *ddbLambdaStore) PutConnection(ctx context.Context, conn ddb.Connection) (ddb.Connection, error) {
	return s.store.PutConnection(ctx, conn)
}

func (s *ddbLambdaStore) GetConnection(ctx context.Context, connectionID string) (ddb.Connection, error) {
	return s.store.GetConnection(ctx, connectionID)
}

func (s *ddbLambdaStore) DeleteConnection(ctx context.Context, connectionID string) (ddb.Connection, bool, error) {
	if !isValidDDBKeyPart(connectionID) {
		return ddb.Connection{}, false, fmt.Errorf("%w: invalid connection id", ddb.ErrInvalidInput)
	}
	out, err := s.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			ddb.AttrPK: &types.AttributeValueMemberS{Value: ddb.ConnPK(connectionID)},
			ddb.AttrSK: &types.AttributeValueMemberS{Value: ddb.ConnMetaSK},
		},
		ReturnValues: types.ReturnValueAllOld,
	})
	if err != nil {
		return ddb.Connection{}, false, fmt.Errorf("lambda: delete connection: %w", err)
	}
	if out == nil || len(out.Attributes) == 0 {
		return ddb.Connection{}, false, nil
	}
	conn, err := decodeDDBConnection(out.Attributes)
	if err != nil {
		return ddb.Connection{}, false, err
	}
	return conn, true, nil
}

func (s *ddbLambdaStore) ClearConnectionRoom(ctx context.Context, connectionID string, expectedRoomID string) error {
	return s.store.ClearConnectionRoom(ctx, connectionID, expectedRoomID)
}

func (s *ddbLambdaStore) IsUserBanned(ctx context.Context, userID string) (bool, error) {
	return s.store.IsUserBanned(ctx, userID)
}

func (s *ddbLambdaStore) EnsureUserProfile(ctx context.Context, userID string) error {
	if !isValidDDBKeyPart(userID) {
		return fmt.Errorf("%w: invalid user id", ddb.ErrInvalidInput)
	}
	nowStr := s.now().Format(fixedUTCTimeFormat)
	_, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item: map[string]types.AttributeValue{
			ddb.AttrPK:  &types.AttributeValueMemberS{Value: ddb.UserPK(userID)},
			ddb.AttrSK:  &types.AttributeValueMemberS{Value: ddb.UserProfileSK},
			"userId":    &types.AttributeValueMemberS{Value: userID},
			"banned":    &types.AttributeValueMemberBOOL{Value: false},
			"createdAt": &types.AttributeValueMemberS{Value: nowStr},
			"updatedAt": &types.AttributeValueMemberS{Value: nowStr},
		},
		ConditionExpression: aws.String("attribute_not_exists(PK) AND attribute_not_exists(SK)"),
	})
	if err != nil {
		if isDDBConditionalCheckFailed(err) {
			return nil
		}
		return fmt.Errorf("lambda: ensure user profile: %w", err)
	}
	return nil
}

func (s *ddbLambdaStore) EnqueueRandomIfIdle(ctx context.Context, entry ddb.QueueEntry) (ddb.QueueEntry, error) {
	if !isValidDDBKeyPart(entry.ConnectionID) || !isValidDDBKeyPart(entry.UserID) {
		return ddb.QueueEntry{}, fmt.Errorf("%w: invalid connection or user id", ddb.ErrInvalidInput)
	}

	now := s.now()
	joinedAt := entry.JoinedAt.UTC()
	if entry.JoinedAt.IsZero() {
		joinedAt = now
	}
	expiresAt := joinedAt.Add(ddb.QueueTTL).Unix()
	if expiresAt <= now.Unix() {
		return ddb.QueueEntry{}, fmt.Errorf("%w: queue entry already expired", ddb.ErrInvalidInput)
	}
	nickname := matching.NormalizeNickname(entry.Nickname)

	_, err := s.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{
			{
				ConditionCheck: &types.ConditionCheck{
					TableName: aws.String(s.tableName),
					Key: map[string]types.AttributeValue{
						ddb.AttrPK: &types.AttributeValueMemberS{Value: ddb.ConnPK(entry.ConnectionID)},
						ddb.AttrSK: &types.AttributeValueMemberS{Value: ddb.ConnMetaSK},
					},
					ConditionExpression: aws.String("attribute_exists(PK) AND attribute_exists(SK) AND userId = :userId AND (attribute_not_exists(roomId) OR roomId = :empty) AND #ttl > :now"),
					ExpressionAttributeNames: map[string]string{
						"#ttl": ddb.AttrTTL,
					},
					ExpressionAttributeValues: map[string]types.AttributeValue{
						":userId": &types.AttributeValueMemberS{Value: entry.UserID},
						":empty":  &types.AttributeValueMemberS{Value: ""},
						":now":    &types.AttributeValueMemberN{Value: strconv.FormatInt(now.Unix(), 10)},
					},
				},
			},
			{
				Put: &types.Put{
					TableName: aws.String(s.tableName),
					Item: map[string]types.AttributeValue{
						ddb.AttrPK:     &types.AttributeValueMemberS{Value: ddb.QueueRandomPK},
						ddb.AttrSK:     &types.AttributeValueMemberS{Value: ddb.QueueSK(joinedAt, entry.ConnectionID)},
						"connectionId": &types.AttributeValueMemberS{Value: entry.ConnectionID},
						"userId":       &types.AttributeValueMemberS{Value: entry.UserID},
						"nickname":     &types.AttributeValueMemberS{Value: nickname},
						"joinedAt":     &types.AttributeValueMemberS{Value: joinedAt.Format(fixedUTCTimeFormat)},
						ddb.AttrTTL:    &types.AttributeValueMemberN{Value: strconv.FormatInt(expiresAt, 10)},
					},
					ConditionExpression: aws.String("attribute_not_exists(PK) AND attribute_not_exists(SK)"),
				},
			},
		},
	})
	if err != nil {
		if canceled, ok := asTransactionCanceled(err); ok {
			if len(canceled.CancellationReasons) >= 1 && aws.ToString(canceled.CancellationReasons[0].Code) == "ConditionalCheckFailed" {
				return ddb.QueueEntry{}, fmt.Errorf("%w: %w", ErrConnectionNotIdle, err)
			}
			if len(canceled.CancellationReasons) >= 2 && aws.ToString(canceled.CancellationReasons[1].Code) == "ConditionalCheckFailed" {
				return ddb.QueueEntry{}, fmt.Errorf("%w: %w", ddb.ErrAlreadyExists, err)
			}
			return ddb.QueueEntry{}, fmt.Errorf("%w: %w", ErrConnectionNotIdle, err)
		}
		return ddb.QueueEntry{}, fmt.Errorf("lambda: enqueue random if idle: %w", err)
	}

	return ddb.QueueEntry{
		ConnectionID: entry.ConnectionID,
		UserID:       entry.UserID,
		Nickname:     nickname,
		JoinedAt:     joinedAt,
		ExpiresAt:    expiresAt,
	}, nil
}

func (s *ddbLambdaStore) DequeueRandom(ctx context.Context, joinedAt time.Time, connectionID string) error {
	return s.store.DequeueRandom(ctx, joinedAt, connectionID)
}

func (s *ddbLambdaStore) DequeueRandomIfPresent(ctx context.Context, joinedAt time.Time, connectionID string) (bool, error) {
	if joinedAt.IsZero() || !isValidDDBKeyPart(connectionID) {
		return false, fmt.Errorf("%w: invalid queue key", ddb.ErrInvalidInput)
	}
	_, err := s.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			ddb.AttrPK: &types.AttributeValueMemberS{Value: ddb.QueueRandomPK},
			ddb.AttrSK: &types.AttributeValueMemberS{Value: ddb.QueueSK(joinedAt, connectionID)},
		},
		ConditionExpression: aws.String("attribute_exists(PK) AND attribute_exists(SK)"),
	})
	if err != nil {
		if isDDBConditionalCheckFailed(err) {
			return false, nil
		}
		return false, fmt.Errorf("lambda: conditional dequeue random: %w", err)
	}
	return true, nil
}

func (s *ddbLambdaStore) ListRandomQueue(ctx context.Context, limit int32) ([]ddb.QueueEntry, error) {
	return s.store.ListRandomQueue(ctx, limit)
}

func (s *ddbLambdaStore) CommitMatch(ctx context.Context, in ddb.MatchCommitInput) (ddb.RoomRecord, error) {
	return s.store.CommitMatch(ctx, in)
}

func (s *ddbLambdaStore) GetRoom(ctx context.Context, roomID string) (ddb.RoomRecord, error) {
	return s.store.GetRoom(ctx, roomID)
}

func (s *ddbLambdaStore) CloseRoom(ctx context.Context, roomID string) error {
	return s.store.CloseRoom(ctx, roomID)
}

func (s *ddbLambdaStore) IsBlocked(ctx context.Context, userA string, userB string) (bool, error) {
	return s.store.IsBlocked(ctx, userA, userB)
}

func (s *ddbLambdaStore) PutBlock(ctx context.Context, blockerID string, targetUserID string) (safety.BlockRecord, error) {
	return s.store.PutBlock(ctx, blockerID, targetUserID)
}

func (s *ddbLambdaStore) PutReport(ctx context.Context, reporterID string, targetUserID string, roomID string, reason string) (safety.ReportRecord, error) {
	return s.store.PutReport(ctx, reporterID, targetUserID, roomID, reason)
}

func (s *ddbLambdaStore) GetCallSession(ctx context.Context, roomID string) (call.Session, error) {
	if !isValidDDBKeyPart(roomID) {
		return call.Session{}, fmt.Errorf("%w: invalid room id", ddb.ErrInvalidInput)
	}
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			ddb.AttrPK: &types.AttributeValueMemberS{Value: ddb.RoomPK(roomID)},
			ddb.AttrSK: &types.AttributeValueMemberS{Value: roomCallSK},
		},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return call.Session{}, fmt.Errorf("lambda: get call session: %w", err)
	}
	if len(out.Item) == 0 {
		return call.NewSession(), nil
	}
	ttlVal, err := getDDBInt64Attr(out.Item, ddb.AttrTTL)
	if err != nil {
		return call.Session{}, err
	}
	if ttlVal > 0 && s.now().Unix() >= ttlVal {
		return call.NewSession(), nil
	}
	callID, err := getDDBUint64Attr(out.Item, "callId")
	if err != nil {
		return call.Session{}, err
	}
	state := call.State(getDDBStringAttr(out.Item, "state"))
	if state == "" {
		state = call.StateIdle
	}
	return call.Session{
		CallID:       callID,
		CallerID:     getDDBStringAttr(out.Item, "callerId"),
		CalleeID:     getDDBStringAttr(out.Item, "calleeId"),
		State:        state,
		Provisioning: getDDBBoolAttr(out.Item, "provisioning"),
	}, nil
}

func (s *ddbLambdaStore) SaveCallSession(ctx context.Context, roomID string, expected call.Session, next call.Session) error {
	if !isValidDDBKeyPart(roomID) {
		return fmt.Errorf("%w: invalid room id", ddb.ErrInvalidInput)
	}

	now := s.now()
	expiresAt := now.Add(ddb.RoomTTL).Unix()
	item := map[string]types.AttributeValue{
		ddb.AttrPK:     &types.AttributeValueMemberS{Value: ddb.RoomPK(roomID)},
		ddb.AttrSK:     &types.AttributeValueMemberS{Value: roomCallSK},
		"callId":       &types.AttributeValueMemberN{Value: strconv.FormatUint(next.CallID, 10)},
		"state":        &types.AttributeValueMemberS{Value: string(next.State)},
		"provisioning": &types.AttributeValueMemberBOOL{Value: next.Provisioning},
		"updatedAt":    &types.AttributeValueMemberS{Value: now.Format(fixedUTCTimeFormat)},
		ddb.AttrTTL:    &types.AttributeValueMemberN{Value: strconv.FormatInt(expiresAt, 10)},
	}
	if next.CallerID != "" {
		item["callerId"] = &types.AttributeValueMemberS{Value: next.CallerID}
	}
	if next.CalleeID != "" {
		item["calleeId"] = &types.AttributeValueMemberS{Value: next.CalleeID}
	}

	expState := expected.State
	if expState == "" {
		expState = call.StateIdle
	}

	exprNames := map[string]string{
		"#state":        "state",
		"#provisioning": "provisioning",
	}
	exprValues := map[string]types.AttributeValue{
		":expCallId": &types.AttributeValueMemberN{Value: strconv.FormatUint(expected.CallID, 10)},
		":expState":  &types.AttributeValueMemberS{Value: string(expState)},
		":expProv":   &types.AttributeValueMemberBOOL{Value: expected.Provisioning},
	}

	condExpr := "attribute_exists(PK) AND attribute_exists(SK) AND callId = :expCallId AND #state = :expState AND #provisioning = :expProv"
	if expected.CallID == 0 && expState == call.StateIdle && !expected.Provisioning {
		// Allow overwriting expired CALL items awaiting asynchronous DynamoDB TTL deletion.
		condExpr = "(attribute_not_exists(PK) AND attribute_not_exists(SK)) OR (callId = :expCallId AND #state = :expState AND #provisioning = :expProv) OR (attribute_exists(#ttl) AND #ttl <= :now)"
		exprNames["#ttl"] = ddb.AttrTTL
		exprValues[":now"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(now.Unix(), 10)}
	}

	_, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:                 aws.String(s.tableName),
		Item:                      item,
		ConditionExpression:       aws.String(condExpr),
		ExpressionAttributeNames:  exprNames,
		ExpressionAttributeValues: exprValues,
	})
	if err != nil {
		if isDDBConditionalCheckFailed(err) {
			return fmt.Errorf("%w: %w", ErrCallStateConflict, err)
		}
		return fmt.Errorf("lambda: save call session: %w", err)
	}
	return nil
}

func decodeDDBConnection(item map[string]types.AttributeValue) (ddb.Connection, error) {
	connectedAt, err := getDDBTimeAttr(item, "connectedAt")
	if err != nil {
		return ddb.Connection{}, err
	}
	updatedAt, err := getDDBTimeAttr(item, "updatedAt")
	if err != nil {
		return ddb.Connection{}, err
	}
	ttlVal, err := getDDBInt64Attr(item, ddb.AttrTTL)
	if err != nil {
		return ddb.Connection{}, err
	}
	return ddb.Connection{
		ConnectionID: getDDBStringAttr(item, "connectionId"),
		UserID:       getDDBStringAttr(item, "userId"),
		RoomID:       getDDBStringAttr(item, "roomId"),
		ConnectedAt:  connectedAt,
		UpdatedAt:    updatedAt,
		ExpiresAt:    ttlVal,
	}, nil
}

func isDDBConditionalCheckFailed(err error) bool {
	var condErr *types.ConditionalCheckFailedException
	return errors.As(err, &condErr)
}

func asTransactionCanceled(err error) (*types.TransactionCanceledException, bool) {
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		return canceled, true
	}
	return nil, false
}

func isValidDDBKeyPart(raw string) bool {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsRune(raw, '#') {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return false
		}
	}
	return true
}

func getDDBStringAttr(item map[string]types.AttributeValue, key string) string {
	if av, ok := item[key]; ok {
		if s, ok := av.(*types.AttributeValueMemberS); ok {
			return s.Value
		}
	}
	return ""
}

func getDDBBoolAttr(item map[string]types.AttributeValue, key string) bool {
	if av, ok := item[key]; ok {
		if b, ok := av.(*types.AttributeValueMemberBOOL); ok {
			return b.Value
		}
	}
	return false
}

func getDDBInt64Attr(item map[string]types.AttributeValue, key string) (int64, error) {
	av, ok := item[key]
	if !ok {
		return 0, nil
	}
	n, ok := av.(*types.AttributeValueMemberN)
	if !ok {
		return 0, fmt.Errorf("lambda: attribute %s is not a number", key)
	}
	v, err := strconv.ParseInt(n.Value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("lambda: parse %s: %w", key, err)
	}
	return v, nil
}

func getDDBUint64Attr(item map[string]types.AttributeValue, key string) (uint64, error) {
	av, ok := item[key]
	if !ok {
		return 0, nil
	}
	n, ok := av.(*types.AttributeValueMemberN)
	if !ok {
		return 0, fmt.Errorf("lambda: attribute %s is not a number", key)
	}
	v, err := strconv.ParseUint(n.Value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("lambda: parse %s: %w", key, err)
	}
	return v, nil
}

func getDDBTimeAttr(item map[string]types.AttributeValue, key string) (time.Time, error) {
	raw := getDDBStringAttr(item, key)
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("lambda: parse %s: %w", key, err)
	}
	return t.UTC(), nil
}
