package ddb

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

	"github.com/Keita-0025/patto/apps/api/internal/matching"
	"github.com/Keita-0025/patto/apps/api/internal/room"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

const (
	AttrPK  = "PK"
	AttrSK  = "SK"
	AttrTTL = "ttl"

	ConnMetaSK    = "META"
	QueueRandomPK = "QUEUE#RANDOM"
	RoomMetaSK    = "META"
	UserProfileSK = "PROFILE"
	BlockSKPrefix = "BLOCK#"

	ConnTTL  = 2 * time.Hour
	QueueTTL = 10 * time.Minute
	RoomTTL  = 6 * time.Hour

	// Fixed-width UTC RFC3339Nano preserves chronological FIFO ordering in DynamoDB string sort keys.
	fixedUTCTimeFormat = "2006-01-02T15:04:05.000000000Z"
	maxQueryPages      = 100
)

var (
	ErrInvalidConfig           = errors.New("ddb: invalid config")
	ErrInvalidInput            = errors.New("ddb: invalid input")
	ErrNotFound                = errors.New("ddb: item not found")
	ErrAlreadyExists           = errors.New("ddb: item already exists")
	ErrMatchConflict           = errors.New("ddb: match transaction conflict")
	ErrRoomAlreadyClosed       = errors.New("ddb: room already closed or missing")
	ErrPaginationLimitExceeded = errors.New("ddb: pagination page limit exceeded")
)

type API interface {
	GetItem(ctx context.Context, params *dynamodb.GetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	PutItem(ctx context.Context, params *dynamodb.PutItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	UpdateItem(ctx context.Context, params *dynamodb.UpdateItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
	DeleteItem(ctx context.Context, params *dynamodb.DeleteItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
	Query(ctx context.Context, params *dynamodb.QueryInput, optFns ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	TransactWriteItems(ctx context.Context, params *dynamodb.TransactWriteItemsInput, optFns ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

var _ API = (*dynamodb.Client)(nil)

type Option func(*Store)

func WithClock(fn func() time.Time) Option {
	return func(s *Store) {
		if fn != nil {
			s.nowFn = fn
		}
	}
}

type Store struct {
	client    API
	tableName string
	nowFn     func() time.Time
}

func NewStore(client API, tableName string, opts ...Option) (*Store, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: dynamodb client is required", ErrInvalidConfig)
	}
	trimmedTable := strings.TrimSpace(tableName)
	if !isValidTableName(trimmedTable) {
		return nil, fmt.Errorf("%w: invalid table name", ErrInvalidConfig)
	}
	s := &Store{
		client:    client,
		tableName: trimmedTable,
		nowFn:     time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

func (s *Store) TableName() string {
	if s == nil {
		return ""
	}
	return s.tableName
}

func ConnPK(connectionID string) string {
	return "CONN#" + connectionID
}

func QueueSK(joinedAt time.Time, connectionID string) string {
	return joinedAt.UTC().Format(fixedUTCTimeFormat) + "#" + connectionID
}

func RoomPK(roomID string) string {
	return "ROOM#" + roomID
}

func UserPK(userID string) string {
	return "USER#" + userID
}

func BlockSK(targetUserID string) string {
	return BlockSKPrefix + targetUserID
}

func ReportPK(targetUserID string) string {
	return "REPORT#" + targetUserID
}

func ReportSK(createdAt time.Time, reporterID string) string {
	return createdAt.UTC().Format(fixedUTCTimeFormat) + "#" + reporterID
}

type Connection struct {
	ConnectionID string
	UserID       string
	RoomID       string
	ConnectedAt  time.Time
	UpdatedAt    time.Time
	ExpiresAt    int64
}

type QueueEntry struct {
	ConnectionID string
	UserID       string
	Nickname     string
	JoinedAt     time.Time
	ExpiresAt    int64
}

type MatchCommitInput struct {
	RoomID  string
	Waiting QueueEntry
	Peer    QueueEntry
}

type RoomRecord struct {
	RoomID        string
	UserA         string
	UserB         string
	ConnA         string
	ConnB         string
	UserANickname string
	UserBNickname string
	State         room.State
	CreatedAt     time.Time
	ClosedAt      *time.Time
	ExpiresAt     int64
}

type UserProfile struct {
	UserID       string
	AuthSub      string
	Banned       bool
	BanReason    string
	BanExpiresAt *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (s *Store) PutConnection(ctx context.Context, conn Connection) (Connection, error) {
	if err := s.validateReady(); err != nil {
		return Connection{}, err
	}
	if !isValidKeyPart(conn.ConnectionID) || !isValidKeyPart(conn.UserID) {
		return Connection{}, fmt.Errorf("%w: invalid connection or user id", ErrInvalidInput)
	}
	if conn.RoomID != "" && !isValidKeyPart(conn.RoomID) {
		return Connection{}, fmt.Errorf("%w: invalid room id", ErrInvalidInput)
	}

	now := s.now()
	connectedAt := conn.ConnectedAt.UTC()
	if conn.ConnectedAt.IsZero() {
		connectedAt = now
	}
	expiresAt := now.Add(ConnTTL).Unix()

	item := map[string]types.AttributeValue{
		AttrPK:         strAttr(ConnPK(conn.ConnectionID)),
		AttrSK:         strAttr(ConnMetaSK),
		"connectionId": strAttr(conn.ConnectionID),
		"userId":       strAttr(conn.UserID),
		"connectedAt":  strAttr(connectedAt.Format(fixedUTCTimeFormat)),
		"updatedAt":    strAttr(now.Format(fixedUTCTimeFormat)),
		AttrTTL:        numAttr(expiresAt),
	}
	if conn.RoomID != "" {
		item["roomId"] = strAttr(conn.RoomID)
	}

	_, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item:      item,
	})
	if err != nil {
		return Connection{}, fmt.Errorf("ddb: put connection: %w", err)
	}

	return Connection{
		ConnectionID: conn.ConnectionID,
		UserID:       conn.UserID,
		RoomID:       conn.RoomID,
		ConnectedAt:  connectedAt,
		UpdatedAt:    now,
		ExpiresAt:    expiresAt,
	}, nil
}

func (s *Store) GetConnection(ctx context.Context, connectionID string) (Connection, error) {
	if err := s.validateReady(); err != nil {
		return Connection{}, err
	}
	if !isValidKeyPart(connectionID) {
		return Connection{}, fmt.Errorf("%w: invalid connection id", ErrInvalidInput)
	}

	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(ConnPK(connectionID)),
			AttrSK: strAttr(ConnMetaSK),
		},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return Connection{}, fmt.Errorf("ddb: get connection: %w", err)
	}
	if len(out.Item) == 0 {
		return Connection{}, ErrNotFound
	}

	conn, err := decodeConnection(out.Item)
	if err != nil {
		return Connection{}, err
	}
	if conn.ExpiresAt > 0 && s.now().Unix() >= conn.ExpiresAt {
		return Connection{}, ErrNotFound
	}
	return conn, nil
}

func (s *Store) DeleteConnection(ctx context.Context, connectionID string) error {
	if err := s.validateReady(); err != nil {
		return err
	}
	if !isValidKeyPart(connectionID) {
		return fmt.Errorf("%w: invalid connection id", ErrInvalidInput)
	}

	_, err := s.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(ConnPK(connectionID)),
			AttrSK: strAttr(ConnMetaSK),
		},
	})
	if err != nil {
		return fmt.Errorf("ddb: delete connection: %w", err)
	}
	return nil
}

func (s *Store) ClearConnectionRoom(ctx context.Context, connectionID string, expectedRoomID string) error {
	if err := s.validateReady(); err != nil {
		return err
	}
	if !isValidKeyPart(connectionID) || !isValidKeyPart(expectedRoomID) {
		return fmt.Errorf("%w: invalid connection or room id", ErrInvalidInput)
	}

	now := s.now()
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(ConnPK(connectionID)),
			AttrSK: strAttr(ConnMetaSK),
		},
		UpdateExpression:    aws.String("REMOVE roomId SET updatedAt = :updatedAt"),
		ConditionExpression: aws.String("attribute_exists(PK) AND attribute_exists(SK) AND roomId = :roomId"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":roomId":    strAttr(expectedRoomID),
			":updatedAt": strAttr(now.Format(fixedUTCTimeFormat)),
		},
	})
	if err != nil {
		if isConditionalCheckFailed(err) {
			return ErrNotFound
		}
		return fmt.Errorf("ddb: clear connection room: %w", err)
	}
	return nil
}

func (s *Store) EnqueueRandom(ctx context.Context, entry QueueEntry) (QueueEntry, error) {
	if err := s.validateReady(); err != nil {
		return QueueEntry{}, err
	}
	if !isValidKeyPart(entry.ConnectionID) || !isValidKeyPart(entry.UserID) {
		return QueueEntry{}, fmt.Errorf("%w: invalid connection or user id", ErrInvalidInput)
	}

	now := s.now()
	joinedAt := entry.JoinedAt.UTC()
	if entry.JoinedAt.IsZero() {
		joinedAt = now
	}
	expiresAt := joinedAt.Add(QueueTTL).Unix()
	if expiresAt <= now.Unix() {
		return QueueEntry{}, fmt.Errorf("%w: queue entry already expired", ErrInvalidInput)
	}
	nickname := matching.NormalizeNickname(entry.Nickname)

	_, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item: map[string]types.AttributeValue{
			AttrPK:         strAttr(QueueRandomPK),
			AttrSK:         strAttr(QueueSK(joinedAt, entry.ConnectionID)),
			"connectionId": strAttr(entry.ConnectionID),
			"userId":       strAttr(entry.UserID),
			"nickname":     strAttr(nickname),
			"joinedAt":     strAttr(joinedAt.Format(fixedUTCTimeFormat)),
			AttrTTL:        numAttr(expiresAt),
		},
		ConditionExpression: aws.String("attribute_not_exists(PK) AND attribute_not_exists(SK)"),
	})
	if err != nil {
		if isConditionalCheckFailed(err) {
			return QueueEntry{}, fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return QueueEntry{}, fmt.Errorf("ddb: enqueue random: %w", err)
	}

	return QueueEntry{
		ConnectionID: entry.ConnectionID,
		UserID:       entry.UserID,
		Nickname:     nickname,
		JoinedAt:     joinedAt,
		ExpiresAt:    expiresAt,
	}, nil
}

func (s *Store) DequeueRandom(ctx context.Context, joinedAt time.Time, connectionID string) error {
	if err := s.validateReady(); err != nil {
		return err
	}
	if joinedAt.IsZero() || !isValidKeyPart(connectionID) {
		return fmt.Errorf("%w: invalid queue key", ErrInvalidInput)
	}

	_, err := s.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(QueueRandomPK),
			AttrSK: strAttr(QueueSK(joinedAt, connectionID)),
		},
	})
	if err != nil {
		return fmt.Errorf("ddb: dequeue random: %w", err)
	}
	return nil
}

func (s *Store) ListRandomQueue(ctx context.Context, limit int32) ([]QueueEntry, error) {
	if err := s.validateReady(); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: limit must be non-negative", ErrInvalidInput)
	}

	now := s.now()
	nowUnix := now.Unix()
	minSK := now.Add(-QueueTTL).UTC().Format(fixedUTCTimeFormat)

	var entries []QueueEntry
	var startKey map[string]types.AttributeValue
	for range maxQueryPages {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ddb: list random queue: %w", err)
		}

		// DynamoDB evaluates Limit before FilterExpression; bound SK by QueueTTL and follow
		// LastEvaluatedKey so lingering expired items never starve active waiters.
		input := &dynamodb.QueryInput{
			TableName:              aws.String(s.tableName),
			KeyConditionExpression: aws.String("PK = :pk AND SK >= :minSK"),
			FilterExpression:       aws.String("#ttl > :now"),
			ExpressionAttributeNames: map[string]string{
				"#ttl": AttrTTL,
			},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk":    strAttr(QueueRandomPK),
				":minSK": strAttr(minSK),
				":now":   numAttr(nowUnix),
			},
			ScanIndexForward:  aws.Bool(true),
			ConsistentRead:    aws.Bool(true),
			ExclusiveStartKey: startKey,
		}
		if limit > 0 {
			input.Limit = aws.Int32(limit)
		}

		out, err := s.client.Query(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("ddb: list random queue: %w", err)
		}

		for _, item := range out.Items {
			entry, err := decodeQueueEntry(item)
			if err != nil {
				return nil, err
			}
			if entry.ExpiresAt > 0 && nowUnix >= entry.ExpiresAt {
				continue
			}
			entries = append(entries, entry)
			if limit > 0 && len(entries) >= int(limit) {
				return entries[:limit], nil
			}
		}

		if len(out.LastEvaluatedKey) == 0 {
			return entries, nil
		}
		startKey = out.LastEvaluatedKey
	}

	return nil, fmt.Errorf("ddb: list random queue: %w", ErrPaginationLimitExceeded)
}

func (s *Store) CommitMatch(ctx context.Context, in MatchCommitInput) (RoomRecord, error) {
	if err := s.validateReady(); err != nil {
		return RoomRecord{}, err
	}
	if !isValidKeyPart(in.RoomID) ||
		!isValidKeyPart(in.Waiting.ConnectionID) || !isValidKeyPart(in.Waiting.UserID) ||
		!isValidKeyPart(in.Peer.ConnectionID) || !isValidKeyPart(in.Peer.UserID) {
		return RoomRecord{}, fmt.Errorf("%w: invalid match identifiers", ErrInvalidInput)
	}
	if in.Waiting.JoinedAt.IsZero() {
		return RoomRecord{}, fmt.Errorf("%w: waiting queue timestamp is required", ErrInvalidInput)
	}
	if in.Waiting.ConnectionID == in.Peer.ConnectionID {
		return RoomRecord{}, fmt.Errorf("%w: duplicate connection id", ErrInvalidInput)
	}

	now := s.now()
	domainRoom, err := room.New(
		room.ID(in.RoomID),
		room.UserID(in.Waiting.UserID),
		room.UserID(in.Peer.UserID),
		now,
	)
	if err != nil {
		return RoomRecord{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}

	nickA := matching.NormalizeNickname(in.Waiting.Nickname)
	nickB := matching.NormalizeNickname(in.Peer.Nickname)
	nowUnix := now.Unix()
	nowStr := now.Format(fixedUTCTimeFormat)
	roomExpiresAt := now.Add(RoomTTL).Unix()
	connExpiresAt := now.Add(ConnTTL).Unix()

	transactItems := make([]types.TransactWriteItem, 0, 5)

	transactItems = append(transactItems, types.TransactWriteItem{
		Delete: &types.Delete{
			TableName: aws.String(s.tableName),
			Key: map[string]types.AttributeValue{
				AttrPK: strAttr(QueueRandomPK),
				AttrSK: strAttr(QueueSK(in.Waiting.JoinedAt, in.Waiting.ConnectionID)),
			},
			ConditionExpression: aws.String("attribute_exists(PK) AND attribute_exists(SK) AND userId = :userId AND #ttl > :now"),
			ExpressionAttributeNames: map[string]string{
				"#ttl": AttrTTL,
			},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":userId": strAttr(in.Waiting.UserID),
				":now":    numAttr(nowUnix),
			},
		},
	})

	if !in.Peer.JoinedAt.IsZero() {
		transactItems = append(transactItems, types.TransactWriteItem{
			Delete: &types.Delete{
				TableName: aws.String(s.tableName),
				Key: map[string]types.AttributeValue{
					AttrPK: strAttr(QueueRandomPK),
					AttrSK: strAttr(QueueSK(in.Peer.JoinedAt, in.Peer.ConnectionID)),
				},
				ConditionExpression: aws.String("attribute_exists(PK) AND attribute_exists(SK) AND userId = :userId AND #ttl > :now"),
				ExpressionAttributeNames: map[string]string{
					"#ttl": AttrTTL,
				},
				ExpressionAttributeValues: map[string]types.AttributeValue{
					":userId": strAttr(in.Peer.UserID),
					":now":    numAttr(nowUnix),
				},
			},
		})
	}

	transactItems = append(transactItems,
		types.TransactWriteItem{
			Put: &types.Put{
				TableName: aws.String(s.tableName),
				Item: map[string]types.AttributeValue{
					AttrPK:          strAttr(RoomPK(string(domainRoom.ID))),
					AttrSK:          strAttr(RoomMetaSK),
					"roomId":        strAttr(string(domainRoom.ID)),
					"state":         strAttr(string(domainRoom.State)),
					"userA":         strAttr(in.Waiting.UserID),
					"userB":         strAttr(in.Peer.UserID),
					"connA":         strAttr(in.Waiting.ConnectionID),
					"connB":         strAttr(in.Peer.ConnectionID),
					"userANickname": strAttr(nickA),
					"userBNickname": strAttr(nickB),
					"createdAt":     strAttr(nowStr),
					AttrTTL:         numAttr(roomExpiresAt),
				},
				ConditionExpression: aws.String("attribute_not_exists(PK) AND attribute_not_exists(SK)"),
			},
		},
		buildConnRoomUpdate(s.tableName, in.Waiting.ConnectionID, in.Waiting.UserID, string(domainRoom.ID), nowStr, nowUnix, connExpiresAt),
		buildConnRoomUpdate(s.tableName, in.Peer.ConnectionID, in.Peer.UserID, string(domainRoom.ID), nowStr, nowUnix, connExpiresAt),
	)

	_, err = s.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: transactItems,
	})
	if err != nil {
		if isMatchConflictError(err) {
			return RoomRecord{}, fmt.Errorf("%w: %w", ErrMatchConflict, err)
		}
		return RoomRecord{}, fmt.Errorf("ddb: commit match: %w", err)
	}

	return RoomRecord{
		RoomID:        string(domainRoom.ID),
		UserA:         in.Waiting.UserID,
		UserB:         in.Peer.UserID,
		ConnA:         in.Waiting.ConnectionID,
		ConnB:         in.Peer.ConnectionID,
		UserANickname: nickA,
		UserBNickname: nickB,
		State:         domainRoom.State,
		CreatedAt:     now,
		ExpiresAt:     roomExpiresAt,
	}, nil
}

func isMatchConflictError(err error) bool {
	var canceled *types.TransactionCanceledException
	if !errors.As(err, &canceled) {
		return false
	}
	if len(canceled.CancellationReasons) == 0 {
		return true
	}
	for _, r := range canceled.CancellationReasons {
		code := aws.ToString(r.Code)
		if code == "ConditionalCheckFailed" || code == "TransactionConflict" {
			return true
		}
	}
	return false
}

func buildConnRoomUpdate(tableName, connID, userID, roomID, nowStr string, nowUnix, connTTL int64) types.TransactWriteItem {
	return types.TransactWriteItem{
		Update: &types.Update{
			TableName: aws.String(tableName),
			Key: map[string]types.AttributeValue{
				AttrPK: strAttr(ConnPK(connID)),
				AttrSK: strAttr(ConnMetaSK),
			},
			UpdateExpression:    aws.String("SET roomId = :roomId, updatedAt = :updatedAt, #ttl = :connTTL"),
			ConditionExpression: aws.String("attribute_exists(PK) AND attribute_exists(SK) AND userId = :userId AND (attribute_not_exists(roomId) OR roomId = :empty) AND #ttl > :now"),
			ExpressionAttributeNames: map[string]string{
				"#ttl": AttrTTL,
			},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":roomId":    strAttr(roomID),
				":updatedAt": strAttr(nowStr),
				":connTTL":   numAttr(connTTL),
				":userId":    strAttr(userID),
				":empty":     strAttr(""),
				":now":       numAttr(nowUnix),
			},
		},
	}
}

func (s *Store) GetRoom(ctx context.Context, roomID string) (RoomRecord, error) {
	if err := s.validateReady(); err != nil {
		return RoomRecord{}, err
	}
	if !isValidKeyPart(roomID) {
		return RoomRecord{}, fmt.Errorf("%w: invalid room id", ErrInvalidInput)
	}

	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(RoomPK(roomID)),
			AttrSK: strAttr(RoomMetaSK),
		},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return RoomRecord{}, fmt.Errorf("ddb: get room: %w", err)
	}
	if len(out.Item) == 0 {
		return RoomRecord{}, ErrNotFound
	}

	rec, err := decodeRoomRecord(out.Item)
	if err != nil {
		return RoomRecord{}, err
	}
	if rec.ExpiresAt > 0 && s.now().Unix() >= rec.ExpiresAt {
		return RoomRecord{}, ErrNotFound
	}
	return rec, nil
}

func (s *Store) CloseRoom(ctx context.Context, roomID string) error {
	if err := s.validateReady(); err != nil {
		return err
	}
	if !isValidKeyPart(roomID) {
		return fmt.Errorf("%w: invalid room id", ErrInvalidInput)
	}

	now := s.now()
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(RoomPK(roomID)),
			AttrSK: strAttr(RoomMetaSK),
		},
		UpdateExpression:    aws.String("SET #state = :closed, closedAt = :closedAt"),
		ConditionExpression: aws.String("attribute_exists(PK) AND attribute_exists(SK) AND #state = :active AND #ttl > :now"),
		ExpressionAttributeNames: map[string]string{
			"#state": "state",
			"#ttl":   AttrTTL,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":active":   strAttr(string(room.StateActive)),
			":closed":   strAttr(string(room.StateClosed)),
			":closedAt": strAttr(now.Format(fixedUTCTimeFormat)),
			":now":      numAttr(now.Unix()),
		},
	})
	if err != nil {
		if isConditionalCheckFailed(err) {
			return fmt.Errorf("%w: %w", ErrRoomAlreadyClosed, err)
		}
		return fmt.Errorf("ddb: close room: %w", err)
	}
	return nil
}

func (s *Store) PutUserProfile(ctx context.Context, profile UserProfile) (UserProfile, error) {
	if err := s.validateReady(); err != nil {
		return UserProfile{}, err
	}
	if !isValidKeyPart(profile.UserID) {
		return UserProfile{}, fmt.Errorf("%w: invalid user id", ErrInvalidInput)
	}
	if profile.AuthSub != "" && strings.TrimSpace(profile.AuthSub) != profile.AuthSub {
		return UserProfile{}, fmt.Errorf("%w: invalid authSub", ErrInvalidInput)
	}
	if profile.BanExpiresAt != nil && profile.BanExpiresAt.IsZero() {
		return UserProfile{}, fmt.Errorf("%w: banExpiresAt must not be zero time", ErrInvalidInput)
	}

	now := s.now()
	createdAt := profile.CreatedAt.UTC()
	if profile.CreatedAt.IsZero() {
		createdAt = now
	}

	item := map[string]types.AttributeValue{
		AttrPK:      strAttr(UserPK(profile.UserID)),
		AttrSK:      strAttr(UserProfileSK),
		"userId":    strAttr(profile.UserID),
		"banned":    &types.AttributeValueMemberBOOL{Value: profile.Banned},
		"createdAt": strAttr(createdAt.Format(fixedUTCTimeFormat)),
		"updatedAt": strAttr(now.Format(fixedUTCTimeFormat)),
	}
	if profile.AuthSub != "" {
		item["authSub"] = strAttr(profile.AuthSub)
	}
	if profile.BanReason != "" {
		item["banReason"] = strAttr(profile.BanReason)
	}
	var normalizedExp *time.Time
	if profile.BanExpiresAt != nil {
		exp := profile.BanExpiresAt.UTC()
		normalizedExp = &exp
		item["banExpiresAt"] = strAttr(exp.Format(fixedUTCTimeFormat))
	}

	_, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item:      item,
	})
	if err != nil {
		return UserProfile{}, fmt.Errorf("ddb: put user profile: %w", err)
	}

	out := profile
	out.BanExpiresAt = normalizedExp
	out.CreatedAt = createdAt
	out.UpdatedAt = now
	return out, nil
}

func (s *Store) GetUserProfile(ctx context.Context, userID string) (UserProfile, error) {
	if err := s.validateReady(); err != nil {
		return UserProfile{}, err
	}
	if !isValidKeyPart(userID) {
		return UserProfile{}, fmt.Errorf("%w: invalid user id", ErrInvalidInput)
	}

	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(UserPK(userID)),
			AttrSK: strAttr(UserProfileSK),
		},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return UserProfile{}, fmt.Errorf("ddb: get user profile: %w", err)
	}
	if len(out.Item) == 0 {
		return UserProfile{}, ErrNotFound
	}
	return decodeUserProfile(out.Item)
}

func (s *Store) BanUser(ctx context.Context, userID string, reason string, expiresAt *time.Time) error {
	if err := s.validateReady(); err != nil {
		return err
	}
	if !isValidKeyPart(userID) {
		return fmt.Errorf("%w: invalid user id", ErrInvalidInput)
	}
	cleanedReason := strings.TrimSpace(reason)
	if cleanedReason == "" {
		return fmt.Errorf("%w: ban reason is required", ErrInvalidInput)
	}
	now := s.now()
	if expiresAt != nil && (expiresAt.IsZero() || !expiresAt.After(now)) {
		return fmt.Errorf("%w: ban expiration must be in the future", ErrInvalidInput)
	}

	nowStr := now.Format(fixedUTCTimeFormat)
	values := map[string]types.AttributeValue{
		":userId":    strAttr(userID),
		":banned":    &types.AttributeValueMemberBOOL{Value: true},
		":banReason": strAttr(cleanedReason),
		":now":       strAttr(nowStr),
	}

	updateExpr := "SET userId = :userId, banned = :banned, banReason = :banReason, updatedAt = :now, createdAt = if_not_exists(createdAt, :now) REMOVE banExpiresAt"
	if expiresAt != nil {
		values[":banExpiresAt"] = strAttr(expiresAt.UTC().Format(fixedUTCTimeFormat))
		updateExpr = "SET userId = :userId, banned = :banned, banReason = :banReason, banExpiresAt = :banExpiresAt, updatedAt = :now, createdAt = if_not_exists(createdAt, :now)"
	}

	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(UserPK(userID)),
			AttrSK: strAttr(UserProfileSK),
		},
		UpdateExpression:          aws.String(updateExpr),
		ExpressionAttributeValues: values,
	})
	if err != nil {
		return fmt.Errorf("ddb: ban user: %w", err)
	}
	return nil
}

func (s *Store) IsUserBanned(ctx context.Context, userID string) (bool, error) {
	profile, err := s.GetUserProfile(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if !profile.Banned {
		return false, nil
	}
	bans := []safety.BanRecord{
		{
			UserID:    safety.UserID(profile.UserID),
			Reason:    profile.BanReason,
			ExpiresAt: profile.BanExpiresAt,
			CreatedAt: profile.UpdatedAt,
		},
	}
	return safety.IsBanned(bans, safety.UserID(profile.UserID), s.now()), nil
}

func (s *Store) PutBlock(ctx context.Context, blockerID string, targetUserID string) (safety.BlockRecord, error) {
	if err := s.validateReady(); err != nil {
		return safety.BlockRecord{}, err
	}
	if !isValidKeyPart(blockerID) || !isValidKeyPart(targetUserID) {
		return safety.BlockRecord{}, fmt.Errorf("%w: invalid user id", ErrInvalidInput)
	}
	rec, err := safety.NewBlock(safety.UserID(blockerID), safety.UserID(targetUserID), s.now())
	if err != nil {
		return safety.BlockRecord{}, err
	}

	_, err = s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item: map[string]types.AttributeValue{
			AttrPK:      strAttr(UserPK(blockerID)),
			AttrSK:      strAttr(BlockSK(targetUserID)),
			"blockerId": strAttr(blockerID),
			"blockedId": strAttr(targetUserID),
			"createdAt": strAttr(rec.CreatedAt.UTC().Format(fixedUTCTimeFormat)),
		},
	})
	if err != nil {
		return safety.BlockRecord{}, fmt.Errorf("ddb: put block: %w", err)
	}
	return rec, nil
}

func (s *Store) IsBlocked(ctx context.Context, userA string, userB string) (bool, error) {
	if err := s.validateReady(); err != nil {
		return false, err
	}
	if !isValidKeyPart(userA) || !isValidKeyPart(userB) || userA == userB {
		return false, fmt.Errorf("%w: invalid user pair", ErrInvalidInput)
	}

	forward, err := s.hasBlockItem(ctx, userA, userB)
	if err != nil {
		return false, err
	}
	if forward {
		return true, nil
	}
	return s.hasBlockItem(ctx, userB, userA)
}

func (s *Store) hasBlockItem(ctx context.Context, blockerID, targetUserID string) (bool, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]types.AttributeValue{
			AttrPK: strAttr(UserPK(blockerID)),
			AttrSK: strAttr(BlockSK(targetUserID)),
		},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return false, fmt.Errorf("ddb: get block: %w", err)
	}
	return len(out.Item) > 0, nil
}

func (s *Store) ListBlocks(ctx context.Context, blockerID string) ([]safety.BlockRecord, error) {
	if err := s.validateReady(); err != nil {
		return nil, err
	}
	if !isValidKeyPart(blockerID) {
		return nil, fmt.Errorf("%w: invalid blocker id", ErrInvalidInput)
	}

	var blocks []safety.BlockRecord
	var startKey map[string]types.AttributeValue
	for range maxQueryPages {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ddb: list blocks: %w", err)
		}

		out, err := s.client.Query(ctx, &dynamodb.QueryInput{
			TableName:              aws.String(s.tableName),
			KeyConditionExpression: aws.String("PK = :pk AND begins_with(SK, :prefix)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk":     strAttr(UserPK(blockerID)),
				":prefix": strAttr(BlockSKPrefix),
			},
			ConsistentRead:    aws.Bool(true),
			ExclusiveStartKey: startKey,
		})
		if err != nil {
			return nil, fmt.Errorf("ddb: list blocks: %w", err)
		}

		for _, item := range out.Items {
			createdAt, err := getTimeAttr(item, "createdAt")
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, safety.BlockRecord{
				BlockerID: safety.UserID(getStringAttr(item, "blockerId")),
				BlockedID: safety.UserID(getStringAttr(item, "blockedId")),
				CreatedAt: createdAt,
			})
		}

		if len(out.LastEvaluatedKey) == 0 {
			return blocks, nil
		}
		startKey = out.LastEvaluatedKey
	}
	return nil, fmt.Errorf("ddb: list blocks: %w", ErrPaginationLimitExceeded)
}

func (s *Store) PutReport(ctx context.Context, reporterID string, targetUserID string, roomID string, reason string) (safety.ReportRecord, error) {
	if err := s.validateReady(); err != nil {
		return safety.ReportRecord{}, err
	}
	if !isValidKeyPart(reporterID) || !isValidKeyPart(targetUserID) || !isValidKeyPart(roomID) {
		return safety.ReportRecord{}, fmt.Errorf("%w: invalid report identifiers", ErrInvalidInput)
	}
	rec, err := safety.NewReport(safety.UserID(reporterID), safety.UserID(targetUserID), roomID, reason, s.now())
	if err != nil {
		return safety.ReportRecord{}, err
	}

	_, err = s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item: map[string]types.AttributeValue{
			AttrPK:       strAttr(ReportPK(targetUserID)),
			AttrSK:       strAttr(ReportSK(rec.CreatedAt, reporterID)),
			"reporterId": strAttr(reporterID),
			"targetId":   strAttr(targetUserID),
			"roomId":     strAttr(roomID),
			"reason":     strAttr(rec.Reason),
			"createdAt":  strAttr(rec.CreatedAt.UTC().Format(fixedUTCTimeFormat)),
		},
		ConditionExpression: aws.String("attribute_not_exists(PK) AND attribute_not_exists(SK)"),
	})
	if err != nil {
		if isConditionalCheckFailed(err) {
			return safety.ReportRecord{}, fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return safety.ReportRecord{}, fmt.Errorf("ddb: put report: %w", err)
	}
	return rec, nil
}

func (s *Store) ListReports(ctx context.Context, targetUserID string, limit int32) ([]safety.ReportRecord, error) {
	if err := s.validateReady(); err != nil {
		return nil, err
	}
	if !isValidKeyPart(targetUserID) || limit < 0 {
		return nil, fmt.Errorf("%w: invalid report query", ErrInvalidInput)
	}

	var reports []safety.ReportRecord
	var startKey map[string]types.AttributeValue
	for range maxQueryPages {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ddb: list reports: %w", err)
		}

		input := &dynamodb.QueryInput{
			TableName:              aws.String(s.tableName),
			KeyConditionExpression: aws.String("PK = :pk"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk": strAttr(ReportPK(targetUserID)),
			},
			ScanIndexForward:  aws.Bool(false),
			ConsistentRead:    aws.Bool(true),
			ExclusiveStartKey: startKey,
		}
		if limit > 0 {
			if len(reports) >= int(limit) {
				return reports[:limit], nil
			}
			input.Limit = aws.Int32(limit)
		}

		out, err := s.client.Query(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("ddb: list reports: %w", err)
		}

		for _, item := range out.Items {
			createdAt, err := getTimeAttr(item, "createdAt")
			if err != nil {
				return nil, err
			}
			reports = append(reports, safety.ReportRecord{
				ReporterID: safety.UserID(getStringAttr(item, "reporterId")),
				TargetID:   safety.UserID(getStringAttr(item, "targetId")),
				RoomID:     getStringAttr(item, "roomId"),
				Reason:     getStringAttr(item, "reason"),
				CreatedAt:  createdAt,
			})
			if limit > 0 && len(reports) >= int(limit) {
				return reports[:limit], nil
			}
		}

		if len(out.LastEvaluatedKey) == 0 {
			return reports, nil
		}
		startKey = out.LastEvaluatedKey
	}
	return nil, fmt.Errorf("ddb: list reports: %w", ErrPaginationLimitExceeded)
}

func (s *Store) validateReady() error {
	if s == nil || s.client == nil || s.tableName == "" {
		return ErrInvalidConfig
	}
	return nil
}

func (s *Store) now() time.Time {
	if s.nowFn == nil {
		return time.Now().UTC()
	}
	return s.nowFn().UTC()
}

func strAttr(v string) types.AttributeValue {
	return &types.AttributeValueMemberS{Value: v}
}

func numAttr(v int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)}
}

func getStringAttr(item map[string]types.AttributeValue, key string) string {
	av, ok := item[key]
	if !ok {
		return ""
	}
	if s, ok := av.(*types.AttributeValueMemberS); ok {
		return s.Value
	}
	return ""
}

func getBoolAttr(item map[string]types.AttributeValue, key string) bool {
	av, ok := item[key]
	if !ok {
		return false
	}
	if b, ok := av.(*types.AttributeValueMemberBOOL); ok {
		return b.Value
	}
	return false
}

func getInt64Attr(item map[string]types.AttributeValue, key string) (int64, error) {
	av, ok := item[key]
	if !ok {
		return 0, nil
	}
	n, ok := av.(*types.AttributeValueMemberN)
	if !ok {
		return 0, fmt.Errorf("ddb: attribute %s is not a number", key)
	}
	v, err := strconv.ParseInt(n.Value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ddb: parse %s: %w", key, err)
	}
	return v, nil
}

func getTimeAttr(item map[string]types.AttributeValue, key string) (time.Time, error) {
	raw := getStringAttr(item, key)
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("ddb: parse %s: %w", key, err)
	}
	return t.UTC(), nil
}

func decodeConnection(item map[string]types.AttributeValue) (Connection, error) {
	connectedAt, err := getTimeAttr(item, "connectedAt")
	if err != nil {
		return Connection{}, err
	}
	updatedAt, err := getTimeAttr(item, "updatedAt")
	if err != nil {
		return Connection{}, err
	}
	ttl, err := getInt64Attr(item, AttrTTL)
	if err != nil {
		return Connection{}, err
	}
	return Connection{
		ConnectionID: getStringAttr(item, "connectionId"),
		UserID:       getStringAttr(item, "userId"),
		RoomID:       getStringAttr(item, "roomId"),
		ConnectedAt:  connectedAt,
		UpdatedAt:    updatedAt,
		ExpiresAt:    ttl,
	}, nil
}

func decodeQueueEntry(item map[string]types.AttributeValue) (QueueEntry, error) {
	joinedAt, err := getTimeAttr(item, "joinedAt")
	if err != nil {
		return QueueEntry{}, err
	}
	ttl, err := getInt64Attr(item, AttrTTL)
	if err != nil {
		return QueueEntry{}, err
	}
	return QueueEntry{
		ConnectionID: getStringAttr(item, "connectionId"),
		UserID:       getStringAttr(item, "userId"),
		Nickname:     getStringAttr(item, "nickname"),
		JoinedAt:     joinedAt,
		ExpiresAt:    ttl,
	}, nil
}

func decodeRoomRecord(item map[string]types.AttributeValue) (RoomRecord, error) {
	createdAt, err := getTimeAttr(item, "createdAt")
	if err != nil {
		return RoomRecord{}, err
	}
	closedAtVal, err := getTimeAttr(item, "closedAt")
	if err != nil {
		return RoomRecord{}, err
	}
	var closedAt *time.Time
	if !closedAtVal.IsZero() {
		closedAt = &closedAtVal
	}
	ttl, err := getInt64Attr(item, AttrTTL)
	if err != nil {
		return RoomRecord{}, err
	}
	return RoomRecord{
		RoomID:        getStringAttr(item, "roomId"),
		UserA:         getStringAttr(item, "userA"),
		UserB:         getStringAttr(item, "userB"),
		ConnA:         getStringAttr(item, "connA"),
		ConnB:         getStringAttr(item, "connB"),
		UserANickname: getStringAttr(item, "userANickname"),
		UserBNickname: getStringAttr(item, "userBNickname"),
		State:         room.State(getStringAttr(item, "state")),
		CreatedAt:     createdAt,
		ClosedAt:      closedAt,
		ExpiresAt:     ttl,
	}, nil
}

func decodeUserProfile(item map[string]types.AttributeValue) (UserProfile, error) {
	createdAt, err := getTimeAttr(item, "createdAt")
	if err != nil {
		return UserProfile{}, err
	}
	updatedAt, err := getTimeAttr(item, "updatedAt")
	if err != nil {
		return UserProfile{}, err
	}
	banExpVal, err := getTimeAttr(item, "banExpiresAt")
	if err != nil {
		return UserProfile{}, err
	}
	var banExp *time.Time
	if !banExpVal.IsZero() {
		banExp = &banExpVal
	}
	return UserProfile{
		UserID:       getStringAttr(item, "userId"),
		AuthSub:      getStringAttr(item, "authSub"),
		Banned:       getBoolAttr(item, "banned"),
		BanReason:    getStringAttr(item, "banReason"),
		BanExpiresAt: banExp,
		CreatedAt:    createdAt,
		UpdatedAt:    updatedAt,
	}, nil
}

func isConditionalCheckFailed(err error) bool {
	var condErr *types.ConditionalCheckFailedException
	return errors.As(err, &condErr)
}

func isValidKeyPart(raw string) bool {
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

func isValidTableName(name string) bool {
	if len(name) < 3 || len(name) > 255 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		if !isAlphaNum && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}
