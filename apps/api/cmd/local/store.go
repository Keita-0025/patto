package main

import (
	"errors"
	"sync"
	"time"

	"github.com/Keita-0025/patto/apps/api/internal/call"
	"github.com/Keita-0025/patto/apps/api/internal/matching"
	"github.com/Keita-0025/patto/apps/api/internal/room"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

var (
	errUserBanned       = errors.New("user is banned")
	errNotInRoom        = errors.New("user is not in active room")
	errRoomMismatch     = errors.New("room id does not match active room")
	errInteractionBlock = errors.New("interaction blocked between participants")
	errCallNotActive    = errors.New("call signaling not allowed in current state")
)

type emitFunc func(userID string, eventType string, payload any)

type activeRoom struct {
	room        room.Room
	nicknames   map[room.UserID]string
	callSession call.Session
}

type leaveResult struct {
	RoomID string
	PeerID string
}

type joinResult struct {
	Nickname   string
	Matched    bool
	UserQueued bool
	Match      matching.MatchResult
	Left       *leaveResult
}

type chatDelivery struct {
	RoomID         string
	MessageID      string
	PeerID         string
	SenderNickname string
	Text           string
	SentAt         time.Time
}

type callRequestResult struct {
	RoomID       string
	PeerID       string
	FromNickname string
}

type callAcceptResult struct {
	RoomID   string
	CallID   uint64
	CallerID string
	CalleeID string
}

type callEndResult struct {
	RoomID string
	PeerID string
}

type InMemoryStore struct {
	mu       sync.Mutex
	queue    *matching.Queue
	rooms    map[room.ID]*activeRoom
	userRoom map[room.UserID]room.ID
	userConn map[string]uint64
	blocks   []safety.BlockRecord
	bans     []safety.BanRecord
	reports  []safety.ReportRecord
	nowFn    func() time.Time
	idFn     func() string
}

func NewInMemoryStore() *InMemoryStore {
	return &InMemoryStore{
		queue:    matching.NewQueue(),
		rooms:    make(map[room.ID]*activeRoom),
		userRoom: make(map[room.UserID]room.ID),
		userConn: make(map[string]uint64),
		nowFn:    time.Now,
		idFn:     generateUUIDv4,
	}
}

func (s *InMemoryStore) AddBan(rec safety.BanRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bans = append(s.bans, rec)
}

func (s *InMemoryStore) Reports() []safety.ReportRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]safety.ReportRecord, len(s.reports))
	copy(out, s.reports)
	return out
}

func (s *InMemoryStore) Now() time.Time {
	s.mu.Lock()
	fn := s.nowFn
	s.mu.Unlock()
	if fn == nil {
		return time.Now()
	}
	return fn()
}

func (s *InMemoryStore) AuthorizeTurnCredentials(userID string, roomID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, _, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return err
	}
	if !ar.callSession.CanRelaySignaling() {
		return errCallNotActive
	}
	return nil
}

func (s *InMemoryStore) RegisterConn(userID string, connID uint64, onSwap func(), emit emitFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if onSwap != nil {
		onSwap()
	}
	prevID, hadPrev := s.userConn[userID]
	s.userConn[userID] = connID
	if !hadPrev || prevID == connID {
		return
	}
	s.queue.Remove(matching.UserID(userID))
	if res, ok := s.leaveCurrentRoomLocked(userID, s.nowFn()); ok && res.PeerID != "" && emit != nil {
		emit(res.PeerID, eventPeerLeft, peerLeftPayload{
			RoomID: res.RoomID,
			Reason: "disconnected",
		})
	}
}

func (s *InMemoryStore) CleanupConn(userID string, connID uint64, onRemove func(), emit emitFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if onRemove != nil {
		onRemove()
	}
	if current, ok := s.userConn[userID]; !ok || current != connID {
		return
	}
	delete(s.userConn, userID)
	s.queue.Remove(matching.UserID(userID))
	if res, ok := s.leaveCurrentRoomLocked(userID, s.nowFn()); ok && res.PeerID != "" && emit != nil {
		emit(res.PeerID, eventPeerLeft, peerLeftPayload{
			RoomID: res.RoomID,
			Reason: "disconnected",
		})
	}
}

func (s *InMemoryStore) JoinQueue(userID string, rawNickname string, isConnected func(string) bool, emit emitFunc) (joinResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFn()
	if safety.IsBanned(s.bans, safety.UserID(userID), now) {
		return joinResult{}, errUserBanned
	}

	var left *leaveResult
	if res, ok := s.leaveCurrentRoomLocked(userID, now); ok {
		left = &res
		if res.PeerID != "" && emit != nil {
			emit(res.PeerID, eventPeerLeft, peerLeftPayload{
				RoomID: res.RoomID,
				Reason: "left",
			})
		}
	}

	nickname := matching.NormalizeNickname(rawNickname)
	s.queue.Remove(matching.UserID(userID))
	if err := s.queue.EnqueueWithNickname(matching.UserID(userID), nickname, now); err != nil {
		return joinResult{}, err
	}

	canPair := func(a, b matching.UserID) bool {
		if a == b {
			return false
		}
		if isConnected != nil && (!isConnected(string(a)) || !isConnected(string(b))) {
			return false
		}
		if _, busyA := s.userRoom[room.UserID(a)]; busyA {
			return false
		}
		if _, busyB := s.userRoom[room.UserID(b)]; busyB {
			return false
		}
		return safety.CanInteract(s.blocks, s.bans, safety.UserID(a), safety.UserID(b), now)
	}

	roomID := matching.RoomID(s.idFn())
	match, matched, err := s.queue.DequeueEligiblePair(roomID, now, canPair)
	if err != nil {
		return joinResult{}, err
	}
	if !matched {
		if emit != nil {
			emit(userID, eventMatchQueued, matchQueuedPayload{Nickname: nickname})
		}
		return joinResult{
			Nickname:   nickname,
			Matched:    false,
			UserQueued: true,
			Left:       left,
		}, nil
	}

	newRoom, err := room.New(room.ID(match.RoomID), room.UserID(match.UserA), room.UserID(match.UserB), now)
	if err != nil {
		return joinResult{}, err
	}

	ar := &activeRoom{
		room: newRoom,
		nicknames: map[room.UserID]string{
			room.UserID(match.UserA): match.UserANickname,
			room.UserID(match.UserB): match.UserBNickname,
		},
		callSession: call.NewSession(),
	}
	s.rooms[newRoom.ID] = ar
	s.userRoom[room.UserID(match.UserA)] = newRoom.ID
	s.userRoom[room.UserID(match.UserB)] = newRoom.ID

	if emit != nil {
		emit(string(match.UserA), eventMatchFound, matchFoundPayload{
			RoomID:       string(match.RoomID),
			PeerNickname: match.UserBNickname,
			IsCaller:     true,
		})
		emit(string(match.UserB), eventMatchFound, matchFoundPayload{
			RoomID:       string(match.RoomID),
			PeerNickname: match.UserANickname,
			IsCaller:     false,
		})
	}

	userStillQueued := string(match.UserA) != userID && string(match.UserB) != userID
	if userStillQueued && emit != nil {
		emit(userID, eventMatchQueued, matchQueuedPayload{Nickname: nickname})
	}

	return joinResult{
		Nickname:   nickname,
		Matched:    true,
		UserQueued: userStillQueued,
		Match:      match,
		Left:       left,
	}, nil
}

func (s *InMemoryStore) CancelQueue(userID string, emit emitFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	removed := s.queue.Remove(matching.UserID(userID))
	if removed {
		if emit != nil {
			emit(userID, eventMatchCancelled, struct{}{})
		}
		return true
	}
	if _, inRoom := s.userRoom[room.UserID(userID)]; inRoom {
		return false
	}
	if emit != nil {
		emit(userID, eventMatchCancelled, struct{}{})
	}
	return false
}

func (s *InMemoryStore) activeRoomForUserLocked(userID string, roomID string) (*activeRoom, room.UserID, error) {
	now := s.nowFn()
	if safety.IsBanned(s.bans, safety.UserID(userID), now) {
		return nil, "", errUserBanned
	}
	uid := room.UserID(userID)
	rid, ok := s.userRoom[uid]
	if !ok {
		return nil, "", errNotInRoom
	}
	if roomID == "" || string(rid) != roomID {
		return nil, "", errRoomMismatch
	}
	ar, ok := s.rooms[rid]
	if !ok || ar.room.State != room.StateActive {
		return nil, "", errNotInRoom
	}
	peerID, ok := ar.room.PeerOf(uid)
	if !ok {
		return nil, "", errNotInRoom
	}
	if !safety.CanInteract(s.blocks, s.bans, safety.UserID(userID), safety.UserID(peerID), now) {
		return nil, "", errInteractionBlock
	}
	return ar, peerID, nil
}

func (s *InMemoryStore) ValidateChat(userID string, roomID string, rawText string, emit emitFunc) (chatDelivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return chatDelivery{}, err
	}
	text, err := room.ValidateChatMessage(rawText)
	if err != nil {
		return chatDelivery{}, err
	}
	delivery := chatDelivery{
		RoomID:         string(ar.room.ID),
		MessageID:      s.idFn(),
		PeerID:         string(peerID),
		SenderNickname: ar.nicknames[room.UserID(userID)],
		Text:           text,
		SentAt:         s.nowFn().UTC(),
	}
	if emit != nil {
		sentAt := delivery.SentAt.Format(time.RFC3339)
		emit(delivery.PeerID, eventChatMessage, chatMessagePayload{
			RoomID:         delivery.RoomID,
			MessageID:      delivery.MessageID,
			SenderNickname: delivery.SenderNickname,
			Text:           delivery.Text,
			SentAt:         sentAt,
			FromSelf:       false,
		})
		emit(userID, eventChatMessage, chatMessagePayload{
			RoomID:         delivery.RoomID,
			MessageID:      delivery.MessageID,
			SenderNickname: delivery.SenderNickname,
			Text:           delivery.Text,
			SentAt:         sentAt,
			FromSelf:       true,
		})
	}
	return delivery, nil
}

func (s *InMemoryStore) RequestCall(userID string, roomID string, emit emitFunc) (callRequestResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return callRequestResult{}, err
	}
	next, err := ar.callSession.Request(userID, string(peerID))
	if err != nil {
		return callRequestResult{}, err
	}
	ar.callSession = next
	res := callRequestResult{
		RoomID:       string(ar.room.ID),
		PeerID:       string(peerID),
		FromNickname: ar.nicknames[room.UserID(userID)],
	}
	if emit != nil {
		emit(userID, eventCallRinging, roomActionPayload{RoomID: res.RoomID})
		emit(res.PeerID, eventCallIncoming, callIncomingPayload{
			RoomID:       res.RoomID,
			FromNickname: res.FromNickname,
		})
	}
	return res, nil
}

func (s *InMemoryStore) BeginAcceptCall(userID string, roomID string) (callAcceptResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, _, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return callAcceptResult{}, err
	}
	next, err := ar.callSession.BeginAccept(userID)
	if err != nil {
		return callAcceptResult{}, err
	}
	ar.callSession = next
	return callAcceptResult{
		RoomID:   string(ar.room.ID),
		CallID:   next.CallID,
		CallerID: next.CallerID,
		CalleeID: next.CalleeID,
	}, nil
}

func (s *InMemoryStore) CompleteAcceptCall(roomID string, callID uint64, callerCreds, calleeCreds call.SessionCredentials, emit emitFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, ok := s.rooms[room.ID(roomID)]
	if !ok || ar.room.State != room.StateActive {
		return false
	}
	now := s.nowFn()
	if !safety.CanInteract(s.blocks, s.bans, safety.UserID(ar.callSession.CallerID), safety.UserID(ar.callSession.CalleeID), now) {
		return false
	}
	next, err := ar.callSession.CompleteAccept(callID)
	if err != nil {
		return false
	}
	ar.callSession = next
	if emit != nil {
		emit(next.CallerID, eventCallReady, callReadyPayload{
			RoomID:     roomID,
			ICEServers: callerCreds.ICEServers,
			TTLSeconds: callerCreds.TTLSeconds,
			IsCaller:   true,
		})
		emit(next.CalleeID, eventCallReady, callReadyPayload{
			RoomID:     roomID,
			ICEServers: calleeCreds.ICEServers,
			TTLSeconds: calleeCreds.TTLSeconds,
			IsCaller:   false,
		})
	}
	return true
}

func (s *InMemoryStore) AbortAcceptCall(roomID string, callID uint64, emit emitFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, ok := s.rooms[room.ID(roomID)]
	if !ok || ar.room.State != room.StateActive {
		return false
	}
	next, err := ar.callSession.AbortProvisioning(callID)
	if err != nil {
		return false
	}
	ar.callSession = next
	if emit != nil {
		ended := callEndedPayload{RoomID: roomID, Reason: "failed"}
		emit(next.CallerID, eventCallEnded, ended)
		emit(next.CalleeID, eventCallEnded, ended)
	}
	return true
}

func (s *InMemoryStore) RejectCall(userID string, roomID string, emit emitFunc) (callEndResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return callEndResult{}, err
	}
	next, err := ar.callSession.Reject(userID)
	if err != nil {
		return callEndResult{}, err
	}
	ar.callSession = next
	res := callEndResult{
		RoomID: string(ar.room.ID),
		PeerID: string(peerID),
	}
	if emit != nil {
		ended := callEndedPayload{RoomID: res.RoomID, Reason: "rejected"}
		emit(res.PeerID, eventCallEnded, ended)
		emit(userID, eventCallEnded, ended)
	}
	return res, nil
}

func (s *InMemoryStore) EndCall(userID string, roomID string, emit emitFunc) (callEndResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return callEndResult{}, err
	}
	next, err := ar.callSession.End(userID)
	if err != nil {
		return callEndResult{}, err
	}
	ar.callSession = next
	res := callEndResult{
		RoomID: string(ar.room.ID),
		PeerID: string(peerID),
	}
	if emit != nil {
		ended := callEndedPayload{RoomID: res.RoomID, Reason: "ended"}
		emit(res.PeerID, eventCallEnded, ended)
		emit(userID, eventCallEnded, ended)
	}
	return res, nil
}

func (s *InMemoryStore) PrepareOffer(userID string, roomID string, sdp string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return "", "", err
	}
	if !ar.callSession.CanRelaySignaling() {
		return "", "", errCallNotActive
	}
	if ar.callSession.CallerID != userID {
		return "", "", call.ErrUnauthorizedActor
	}
	if validateErr := call.ValidateSDP("offer", sdp); validateErr != nil {
		return "", "", validateErr
	}
	return string(ar.room.ID), string(peerID), nil
}

func (s *InMemoryStore) PrepareAnswer(userID string, roomID string, sdp string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return "", "", err
	}
	if !ar.callSession.CanRelaySignaling() {
		return "", "", errCallNotActive
	}
	if ar.callSession.CalleeID != userID {
		return "", "", call.ErrUnauthorizedActor
	}
	if validateErr := call.ValidateSDP("answer", sdp); validateErr != nil {
		return "", "", validateErr
	}
	next, err := ar.callSession.MarkActive()
	if err != nil {
		return "", "", err
	}
	ar.callSession = next
	return string(ar.room.ID), string(peerID), nil
}

func (s *InMemoryStore) PrepareICE(userID string, roomID string, candidate string) (string, string, error) {
	if err := call.ValidateRelayCandidate(candidate); err != nil {
		return "", "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return "", "", err
	}
	if !ar.callSession.CanRelaySignaling() {
		return "", "", errCallNotActive
	}
	return string(ar.room.ID), string(peerID), nil
}

func (s *InMemoryStore) LeaveRoom(userID string, roomID string, emit emitFunc) (leaveResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if roomID != "" {
		if rid, ok := s.userRoom[room.UserID(userID)]; !ok || string(rid) != roomID {
			return leaveResult{}, false
		}
	}
	res, ok := s.leaveCurrentRoomLocked(userID, s.nowFn())
	if ok && res.PeerID != "" && emit != nil {
		emit(res.PeerID, eventPeerLeft, peerLeftPayload{
			RoomID: res.RoomID,
			Reason: "left",
		})
	}
	return res, ok
}

func (s *InMemoryStore) BlockPeer(userID string, roomID string, emit emitFunc) (leaveResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFn()
	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return leaveResult{}, err
	}
	rec, err := safety.NewBlock(safety.UserID(userID), safety.UserID(peerID), now)
	if err != nil {
		return leaveResult{}, err
	}
	if !safety.IsBlockedBetween(s.blocks, rec.BlockerID, rec.BlockedID) {
		s.blocks = append(s.blocks, rec)
	}
	res, _ := s.closeRoomLocked(ar.room.ID, room.UserID(userID), now)
	if res.PeerID != "" && emit != nil {
		emit(res.PeerID, eventPeerLeft, peerLeftPayload{
			RoomID: res.RoomID,
			Reason: "left",
		})
	}
	return res, nil
}

func (s *InMemoryStore) ReportPeer(userID string, roomID string, reason string) (safety.ReportRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFn()
	ar, peerID, err := s.activeRoomForUserLocked(userID, roomID)
	if err != nil {
		return safety.ReportRecord{}, err
	}
	for _, existing := range s.reports {
		if existing.ReporterID == safety.UserID(userID) &&
			existing.TargetID == safety.UserID(peerID) &&
			existing.RoomID == string(ar.room.ID) {
			return existing, nil
		}
	}
	rec, err := safety.NewReport(safety.UserID(userID), safety.UserID(peerID), string(ar.room.ID), reason, now)
	if err != nil {
		return safety.ReportRecord{}, err
	}
	s.reports = append(s.reports, rec)
	return rec, nil
}

func (s *InMemoryStore) leaveCurrentRoomLocked(userID string, now time.Time) (leaveResult, bool) {
	uid := room.UserID(userID)
	rid, ok := s.userRoom[uid]
	if !ok {
		return leaveResult{}, false
	}
	return s.closeRoomLocked(rid, uid, now)
}

func (s *InMemoryStore) closeRoomLocked(rid room.ID, actor room.UserID, now time.Time) (leaveResult, bool) {
	ar, ok := s.rooms[rid]
	if !ok {
		delete(s.userRoom, actor)
		return leaveResult{}, false
	}
	peerID, _ := ar.room.PeerOf(actor)
	if closed, err := ar.room.Close(now); err == nil {
		ar.room = closed
	}
	delete(s.rooms, rid)
	delete(s.userRoom, ar.room.Participants[0])
	delete(s.userRoom, ar.room.Participants[1])
	return leaveResult{
		RoomID: string(rid),
		PeerID: string(peerID),
	}, true
}
