package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func newEventTestMux(routes eventRoutes) *http.ServeMux {
	mux := http.NewServeMux()
	registerEventRoutes(mux, routes)
	return mux
}

func startEventWait(ctx context.Context, h http.Handler, body string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/events/wait", strings.NewReader(body)))
		done <- w
	}()
	return done
}

func eventWaitResult(t *testing.T, done <-chan *httptest.ResponseRecorder) eventWaitResponse {
	t.Helper()
	select {
	case w := <-done:
		var result eventWaitResponse
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK || !result.Success {
			t.Fatalf("wait returned HTTP %d: %s (%v)", w.Code, w.Body, err)
		}
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not return")
		return eventWaitResponse{}
	}
}

func assertEventIDs(t *testing.T, result eventWaitResponse, want ...string) {
	t.Helper()
	var ids []string
	for _, event := range result.Messages {
		ids = append(ids, event.ID)
	}
	if result.Status != "matched" || result.TimedOut || !reflect.DeepEqual(ids, want) {
		t.Fatalf("wait returned %+v, want matched IDs %v", result, want)
	}
}

func assertEventWaitPending(t *testing.T, done <-chan *httptest.ResponseRecorder) {
	t.Helper()
	select {
	case w := <-done:
		t.Fatalf("wait ended early: %s", w.Body)
	default:
	}
}

func activeEventSubscribers(b *liveEventBroker) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subscribers)
}

func waitForEventTestCondition(t *testing.T, ready func() bool) {
	t.Helper()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-timeout.C:
			t.Fatal("waiter did not reach the expected state")
		case <-tick.C:
		}
	}
}

func TestEventWaitLiveAfterSuccessfulStore(t *testing.T) {
	store := setupChatStore(t)
	if err := store.StoreChat("123-456@g.us", "Synthetic group", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	mux := newEventTestMux(eventRoutes{broker: &bridgeLiveEvents, messages: store.db})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := startEventWait(ctx, mux, `{"chat_jids":["123-456@g.us"],"timeout_seconds":5}`)
	waitForEventTestCondition(t, func() bool { return activeEventSubscribers(&bridgeLiveEvents) == 1 })

	client := &whatsmeow.Client{}
	body := &waProto.Message{Conversation: proto.String("synthetic reply")}
	mustExec(t, store, `CREATE TRIGGER reject_event BEFORE INSERT ON messages BEGIN SELECT RAISE(FAIL, 'test failure'); END`)
	if handleMessage(client, store, typeEvent("rejected", "123", 100, body), waLog.Noop) {
		t.Fatal("handleMessage succeeded despite the failed write")
	}
	mustExec(t, store, `DROP TRIGGER reject_event`)
	message := typeEvent("live", "123", 101, body)
	message.Info.PushName = "Synthetic sender"
	if !handleMessage(client, store, message, waLog.Noop) {
		t.Fatal("handleMessage did not store the live message")
	}
	result := eventWaitResult(t, done)
	assertEventIDs(t, result, "live")
	if got := result.Messages[0]; got.SenderName != message.Info.PushName || got.Content != body.GetConversation() {
		t.Fatalf("live event = %+v", got)
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM messages WHERE id = 'live'`); n != 1 {
		t.Fatalf("stored messages = %d, want 1", n)
	}
}

func TestEventLiveUsesCommittedMessage(t *testing.T) {
	store := setupChatStore(t)
	const chat = "123-456@g.us"
	if err := store.StoreChat(chat, "Synthetic group", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	client := &whatsmeow.Client{}
	deliver := func(id, sender, content string) {
		t.Helper()
		msg := typeEvent(id, sender, 101, &waProto.Message{Conversation: proto.String(content)})
		if !handleMessage(client, store, msg, waLog.Noop) {
			t.Fatal("handleMessage did not acknowledge the event")
		}
	}
	deliver("shared", "123", "original content")
	if err := store.ApplyEdit("revoked", chat, revokedContent, false, "123"); err != nil {
		t.Fatal(err)
	}
	ch, unsubscribe := bridgeLiveEvents.subscribe(liveEventFilter{chatJIDs: []string{chat}})
	defer unsubscribe()
	deliver("shared", "456", "discarded collision")
	select {
	case <-ch:
		t.Fatal("ID collision published a live event")
	default:
	}
	deliver("revoked", "123", "discarded by revoke")
	select {
	case event := <-ch:
		if event.ID != "revoked" || event.Content != revokedContent {
			t.Fatal("live event did not contain the persisted revocation")
		}
	default:
		t.Fatal("revoked message did not publish a live event")
	}
	var original string
	if err := store.db.QueryRow(`SELECT content FROM messages WHERE chat_jid = ? AND id = 'shared'`, chat).Scan(&original); err != nil || original != "original content" {
		t.Fatalf("collision changed the SQLite row: %v", err)
	}
}

func TestEventWaitDebounce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := &liveEventBroker{}
		mux := newEventTestMux(eventRoutes{broker: broker})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := startEventWait(ctx, mux, `{"debounce_seconds":1,"timeout_seconds":5}`)
		synctest.Wait()
		for _, id := range []string{"one", "two", "three"} {
			broker.Publish(liveMessageEvent{ID: id})
			synctest.Wait()
			time.Sleep(750 * time.Millisecond)
			assertEventWaitPending(t, done)
		}
		time.Sleep(250 * time.Millisecond)
		assertEventIDs(t, eventWaitResult(t, done), "one", "two", "three")
	})
}

func TestEventWaitTimeoutAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := &liveEventBroker{}
		mux := newEventTestMux(eventRoutes{broker: broker})
		done := startEventWait(t.Context(), mux, `{"timeout_seconds":1}`)
		synctest.Wait()
		time.Sleep(time.Second)
		result := eventWaitResult(t, done)
		if result.Status != "timeout" || !result.TimedOut || result.Messages == nil || len(result.Messages) != 0 {
			t.Fatalf("timeout response = %+v", result)
		}

		done = startEventWait(t.Context(), mux, `{"timeout_seconds":1,"debounce_seconds":30}`)
		synctest.Wait()
		broker.Publish(liveMessageEvent{ID: "inside-deadline"})
		synctest.Wait()
		assertEventWaitPending(t, done)
		time.Sleep(time.Second)
		assertEventIDs(t, eventWaitResult(t, done), "inside-deadline")

		ctx, cancel := context.WithCancel(t.Context())
		done = startEventWait(ctx, mux, `{}`)
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case w := <-done:
			if w.Body.Len() != 0 || activeEventSubscribers(broker) != 0 {
				t.Fatalf("canceled wait returned a body or kept a subscription: %s", w.Body)
			}
		default:
			t.Fatal("canceled wait is still running")
		}
	})
}

func TestEventWaitCatchUpOffsetsAndCursor(t *testing.T) {
	store := setupChatStore(t)
	const chat = "123@g.us"
	for _, row := range []struct {
		id, chat, at string
		fromMe       bool
	}{
		{"old", chat, "2026-12-18T21:59:59+02:00", false},
		{"cursor", chat, "2026-12-18T20:00:00Z", false},
		{"tie", chat, "2026-12-18T19:00:00-01:00", false},
		{"own", chat, "2026-12-18T20:00:10Z", true},
		{"other-chat", "456@g.us", "2026-12-18T20:00:20Z", false},
		{"later", chat, "2026-12-18T16:01:00-04:00", false},
	} {
		if err := store.StoreChat(row.chat, "Synthetic group", ts(row.at)); err != nil {
			t.Fatal(err)
		}
		if err := store.StoreMessage(row.id, row.chat, "123", "synthetic text", ts(row.at), row.fromMe, "", "", "", nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.StoreSender("123@s.whatsapp.net", "Synthetic push name", "Synthetic full name", "", ""); err != nil {
		t.Fatal(err)
	}
	mux := newEventTestMux(eventRoutes{broker: &liveEventBroker{}, messages: store.db})
	for _, tc := range []struct {
		body string
		ids  []string
	}{
		{`{"chat_jids":["123@g.us"],"after":"2026-12-18T17:00:00-03:00","timeout_seconds":5,"limit":1}`, []string{"later"}},
		{`{"chat_jids":["123@g.us"],"after":"2026-12-18T20:00:00.000000000","after_message_id":"cursor","timeout_seconds":5}`, []string{"tie", "later"}},
		{`{"after":"2026-12-18T17:00:00.000000000-03:00","include_from_me":true,"timeout_seconds":5}`, []string{"own", "other-chat", "later"}},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		done := startEventWait(ctx, mux, tc.body)
		result := eventWaitResult(t, done)
		cancel()
		assertEventIDs(t, result, tc.ids...)
		last := result.Messages[len(result.Messages)-1]
		if last.Timestamp != "2026-12-18T16:01:00-04:00" || last.ChatName != "Synthetic group" || last.SenderName != "Synthetic full name" {
			t.Fatalf("catch-up event = %+v", last)
		}
	}
}

func TestEventWaitCursorPagesByTimestampChatAndID(t *testing.T) {
	store := setupChatStore(t)
	const firstChat, secondChat = "123@g.us", "456@g.us"
	const sameSecond = "2026-12-18T20:00:00Z"
	for _, chat := range []string{firstChat, secondChat} {
		if err := store.StoreChat(chat, "Synthetic group", ts(sameSecond)); err != nil {
			t.Fatal(err)
		}
	}
	// Insert in reverse order to ensure pagination does not depend on rowid.
	for _, row := range []struct{ chat, id, at string }{
		{secondChat, "C", "2026-12-18T20:00:01Z"},
		{secondChat, "D", sameSecond},
		{firstChat, "C", sameSecond},
		{firstChat, "B", sameSecond},
		{firstChat, "A", sameSecond},
	} {
		if err := store.StoreMessage(row.id, row.chat, "123", "synthetic", ts(row.at), false, "", "", "", nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	mux := newEventTestMux(eventRoutes{broker: &liveEventBroker{}, messages: store.db})
	req := eventWaitRequest{After: "2026-12-18T19:59:59Z", Limit: 1, TimeoutSeconds: 2}
	page := func(expectedID, expectedChat string) liveMessageEvent {
		t.Helper()
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := eventWaitResult(t, startEventWait(ctx, mux, string(body)))
		assertEventIDs(t, result, expectedID)
		if result.Messages[0].ChatJID != expectedChat {
			t.Fatalf("page returned chat %s, want %s", result.Messages[0].ChatJID, expectedChat)
		}
		return result.Messages[0]
	}
	for _, want := range []struct{ id, chat string }{{"A", firstChat}, {"B", firstChat}, {"C", firstChat}, {"D", secondChat}, {"C", secondChat}} {
		last := page(want.id, want.chat)
		req.After, req.AfterMessageID, req.AfterChatJID = last.Timestamp, last.ID, last.ChatJID
	}
	fromFirstC := eventWaitResult(t, startEventWait(t.Context(), mux,
		`{"after_message_id":"C","after_chat_jid":"123@g.us","limit":2,"timeout_seconds":2}`))
	assertEventIDs(t, fromFirstC, "D", "C")
	for _, body := range []string{
		`{"chat_jids":["456@g.us"],"after":"2026-12-18T20:00:00Z","after_message_id":"C","timeout_seconds":1}`,
		`{"after":"2026-12-18T20:00:01Z","after_message_id":"C","timeout_seconds":1}`,
	} {
		if result := eventWaitResult(t, startEventWait(t.Context(), mux, body)); !result.TimedOut {
			t.Fatal("cursor lookup ignored the watch scope or the timestamp of the repeated ID")
		}
	}
	req.After, req.AfterMessageID, req.AfterChatJID = sameSecond, "missing", ""
	page("C", secondChat) // Unknown cursor falls back to a strict timestamp comparison.
}

func TestEventWaitSubscribesBeforeCatchUp(t *testing.T) {
	store := setupChatStore(t)
	store.db.SetMaxOpenConns(1)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO chats(jid) VALUES ('123@g.us');
		INSERT INTO messages (id, chat_jid, timestamp, is_from_me) VALUES ('shared', '123@g.us', '2026-12-18T20:01:00Z', 0)`); err != nil {
		t.Fatal(err)
	}
	broker := &liveEventBroker{}
	mux := newEventTestMux(eventRoutes{broker: broker, messages: store.db})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	initialWaits := store.db.Stats().WaitCount
	done := startEventWait(ctx, mux, `{"after":"2026-12-18T20:00:00Z","debounce_seconds":30,"timeout_seconds":5,"limit":3}`)
	waitForEventTestCondition(t, func() bool { return store.db.Stats().WaitCount > initialWaits })
	if activeEventSubscribers(broker) != 1 {
		t.Fatal("catch-up started without a live subscription")
	}
	broker.Publish(liveMessageEvent{ID: "shared", ChatJID: "123@g.us", Timestamp: "2026-12-18T20:01:00Z"})
	broker.Publish(liveMessageEvent{ID: "shared", ChatJID: "456@g.us", Timestamp: "2026-12-18T20:02:00Z"})
	broker.Publish(liveMessageEvent{ID: "live", ChatJID: "123@g.us", Timestamp: "2026-12-18T20:03:00Z"})
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	result := eventWaitResult(t, done)
	assertEventIDs(t, result, "shared", "shared", "live")
	if result.Messages[1].ChatJID != "456@g.us" {
		t.Fatalf("catch-up duplicate was not removed: %+v", result.Messages)
	}
}

func TestEventWaitFromMe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := &liveEventBroker{}
		mux := newEventTestMux(eventRoutes{broker: broker})
		thirdParty := startEventWait(t.Context(), mux, `{"include_from_me":false}`)
		anySender := startEventWait(t.Context(), mux, `{"include_from_me":true}`)
		synctest.Wait()
		broker.Publish(liveMessageEvent{ID: "own", IsFromMe: true})
		synctest.Wait()
		assertEventIDs(t, eventWaitResult(t, anySender), "own")
		assertEventWaitPending(t, thirdParty)
		broker.Publish(liveMessageEvent{ID: "reply"})
		assertEventIDs(t, eventWaitResult(t, thirdParty), "reply")
	})
}

func TestEventWaitBidirectionalAliases(t *testing.T) {
	mapping, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mapping.Close()
	if _, err := mapping.Exec(`CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE);
		INSERT INTO whatsmeow_lid_map VALUES ('999', '222')`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		watch, arrival string
		original       []string
		resolved       []string
	}{
		{"999@lid", "222@s.whatsapp.net", nil, []string{"222@s.whatsapp.net", "999@lid"}},
		{"222@s.whatsapp.net", "999@lid", nil, []string{"222@s.whatsapp.net", "999@lid"}},
		{"222", "999@lid", nil, []string{"222@s.whatsapp.net", "999@lid"}},
		{"888@lid", "111@s.whatsapp.net", []string{"888@lid"}, []string{"888@lid"}},
	} {
		t.Run(tc.watch, func(t *testing.T) {
			broker := &liveEventBroker{}
			mux := newEventTestMux(eventRoutes{broker: broker, mapping: mapping})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := startEventWait(ctx, mux, fmt.Sprintf(`{"chat_jids":["%s","%s"],"timeout_seconds":5}`, tc.watch, tc.watch))
			waitForEventTestCondition(t, func() bool { return activeEventSubscribers(broker) == 1 })
			broker.Publish(liveMessageEvent{ID: "alias", ChatJID: tc.arrival, aliasJIDs: tc.original})
			result := eventWaitResult(t, done)
			assertEventIDs(t, result, "alias")
			if !reflect.DeepEqual(result.ResolvedChatJIDs, tc.resolved) {
				t.Fatalf("resolved chats = %v", result.ResolvedChatJIDs)
			}
		})
	}
}

func TestEventWaitFirstDirectMessageMatchesSenderAlt(t *testing.T) {
	store := setupChatStore(t)
	const pn, lid = "222@s.whatsapp.net", "999@lid"
	if err := store.StoreChat(pn, "Synthetic contact", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	mapping, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mapping.Close()
	if _, err := mapping.Exec(`CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE)`); err != nil {
		t.Fatal(err)
	}
	mux := newEventTestMux(eventRoutes{broker: &bridgeLiveEvents, messages: store.db, mapping: mapping})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := startEventWait(ctx, mux, `{"chat_jids":["999@lid"],"timeout_seconds":5}`)
	waitForEventTestCondition(t, func() bool { return activeEventSubscribers(&bridgeLiveEvents) == 1 })
	msg := typeEvent("first-dm", "222", 101, &waProto.Message{Conversation: proto.String("synthetic first reply")})
	msg.Info.MessageSource = types.MessageSource{
		Chat: types.NewJID("222", types.DefaultUserServer), Sender: types.NewJID("222", types.DefaultUserServer),
		SenderAlt: types.JID{User: "999", Device: 1, Server: types.HiddenUserServer},
	}
	if !handleMessage(&whatsmeow.Client{}, store, msg, waLog.Noop) {
		t.Fatal("handleMessage did not store the direct message")
	}
	select {
	case w := <-done:
		var result struct {
			ResolvedChatJIDs []string          `json:"resolved_chat_jids"`
			Messages         []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK || len(result.Messages) != 1 {
			t.Fatalf("first DM wait returned HTTP %d with %d events: %v", w.Code, len(result.Messages), err)
		}
		var event liveMessageEvent
		if err := json.Unmarshal(result.Messages[0], &event); err != nil {
			t.Fatal(err)
		}
		if event.ID != "first-dm" || event.ChatJID != pn || !reflect.DeepEqual(result.ResolvedChatJIDs, []string{lid}) {
			t.Fatal("first DM was not delivered under its persisted chat")
		}
		if strings.Contains(string(result.Messages[0]), lid) {
			t.Fatal("internal alias was serialized in the event")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first DM did not wake waiter registered with the LID")
	}
}

type eventStreamRecorder struct {
	*httptest.ResponseRecorder
	frames chan string
}

func TestPersistOutboundPublishesWaitAndStream(t *testing.T) {
	store := setupChatStore(t)
	mux := newEventTestMux(eventRoutes{broker: &bridgeLiveEvents, messages: store.db})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	includingOwn := startEventWait(ctx, mux, `{"include_from_me":true,"timeout_seconds":5}`)
	incomingOnly := startEventWait(ctx, mux, `{"include_from_me":false,"timeout_seconds":5}`)
	startStream := func(flag string) *eventStreamRecorder {
		t.Helper()
		w := &eventStreamRecorder{httptest.NewRecorder(), make(chan string, 8)}
		done := make(chan struct{})
		go func() {
			mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/events/stream?include_from_me="+flag, nil))
			close(done)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
		if frame := nextEventFrame(t, w); frame != ": connected\n\n" {
			t.Fatalf("unexpected SSE preamble: %q", frame)
		}
		return w
	}
	allStream, incomingStream := startStream("true"), startStream("false")
	waitForEventTestCondition(t, func() bool { return activeEventSubscribers(&bridgeLiveEvents) == 4 })

	const chat = "123-456@g.us"
	if err := store.StoreChat(chat, "Synthetic group", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	body := &waProto.Message{Conversation: proto.String("synthetic outbound")}
	persistOutbound(store, chat, "987", "own", body.GetConversation(), time.Unix(99, 0), body, nil)
	result := eventWaitResult(t, includingOwn)
	assertEventIDs(t, result, "own")
	event := result.Messages[0]
	if !event.IsFromMe || event.ChatJID != chat || event.Content != body.GetConversation() {
		t.Fatal("outbound wait event does not match the stored send")
	}
	if frame := nextEventFrame(t, allStream); !strings.HasPrefix(frame, "id: own\nevent: message.sent\n") {
		t.Fatal("outbound send did not produce a message.sent frame")
	}
	if !handleMessage(&whatsmeow.Client{}, store, typeEvent("reply", "123", 100, body), waLog.Noop) {
		t.Fatal("handleMessage did not store the reply")
	}
	assertEventIDs(t, eventWaitResult(t, incomingOnly), "reply")
	if frame := nextEventFrame(t, incomingStream); !strings.HasPrefix(frame, "id: reply\nevent: message.received\n") {
		t.Fatal("SSE stream without include_from_me delivered an outbound message")
	}
}

func nextEventFrame(t *testing.T, w *eventStreamRecorder) string {
	t.Helper()
	select {
	case frame := <-w.frames:
		return frame
	case <-time.After(2 * time.Second):
		t.Fatal("SSE frame did not arrive")
		return ""
	}
}

type blockedEventResponse struct {
	*httptest.ResponseRecorder
	writing  chan time.Time
	release  <-chan struct{}
	deadline time.Time
}

func (w *blockedEventResponse) SetWriteDeadline(at time.Time) error {
	w.deadline = at
	return nil
}

func (w *blockedEventResponse) Write(body []byte) (int, error) {
	w.writing <- w.deadline
	<-w.release
	return w.ResponseRecorder.Write(body)
}

func TestEventWaitReleasesSubscriptionBeforeResponseWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := &liveEventBroker{}
		mux := newEventTestMux(eventRoutes{broker: broker})
		release := make(chan struct{})
		defer close(release)
		w := &blockedEventResponse{ResponseRecorder: httptest.NewRecorder(), writing: make(chan time.Time, 1), release: release}
		go mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/events/wait", strings.NewReader(`{}`)))
		synctest.Wait()
		broker.Publish(liveMessageEvent{ID: "match"})
		synctest.Wait()
		select {
		case deadline := <-w.writing:
			if deadline != time.Now().Add(10*time.Second) {
				t.Fatalf("response write deadline = %s", deadline)
			}
		default:
			t.Fatal("handler did not start writing the response")
		}
		if activeEventSubscribers(broker) != 0 {
			t.Fatal("blocked response write retained a subscriber slot")
		}
	})
}

func TestEventWaitCancellationInterruptsSQL(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		aliases    bool
	}{
		{"aliases", `{"chat_jids":["999@lid"],"timeout_seconds":30}`, true},
		{"catch-up", `{"after":"2026-12-18T20:00:00Z","timeout_seconds":30}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := setupChatStore(t)
			store.db.SetMaxOpenConns(1)
			conn, err := store.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			broker := &liveEventBroker{}
			routes := eventRoutes{broker: broker, messages: store.db}
			if tc.aliases {
				routes.mapping = store.db
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			initialWaits := store.db.Stats().WaitCount
			done := startEventWait(ctx, newEventTestMux(routes), tc.body)
			waitForEventTestCondition(t, func() bool { return store.db.Stats().WaitCount > initialWaits })
			cancel()
			select {
			case w := <-done:
				if w.Body.Len() != 0 || activeEventSubscribers(broker) != 0 {
					t.Fatal("canceled request wrote a response or retained a subscriber slot")
				}
			case <-time.After(time.Second):
				t.Fatal("request did not cancel while the database connection was occupied")
			}
		})
	}
}

func (w *eventStreamRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.frames <- w.Body.String()
	w.Body.Reset()
}

func TestEventStreamSSE(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := &liveEventBroker{}
		mux := newEventTestMux(eventRoutes{broker: broker, keepalive: time.Second})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet,
			"/api/events/stream?chat_jid=111@g.us,222@g.us&chat_jid=333@g.us&include_from_me=1", nil)
		w := &eventStreamRecorder{httptest.NewRecorder(), make(chan string, 8)}
		done := make(chan struct{})
		go func() {
			mux.ServeHTTP(w, req)
			close(done)
		}()
		assertFrame := func(expected string) {
			t.Helper()
			synctest.Wait()
			select {
			case got := <-w.frames:
				if got != expected {
					t.Fatalf("SSE frame = %q, want %q", got, expected)
				}
			default:
				t.Fatalf("SSE frame missing: %q", expected)
			}
		}
		assertFrame(": connected\n\n")
		for header, want := range map[string]string{
			"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "Connection": "keep-alive", "X-Accel-Buffering": "no",
		} {
			if got := w.Header().Get(header); got != want {
				t.Errorf("SSE %s = %q, want %q", header, got, want)
			}
		}
		broker.Publish(liveMessageEvent{ID: "ignored", ChatJID: "444@g.us"})
		for _, spec := range []struct {
			id, chat, kind string
			fromMe         bool
		}{{"in", "222@g.us", "message.received", false}, {"out", "333@g.us", "message.sent", true}} {
			event := liveMessageEvent{ID: spec.id, ChatJID: spec.chat, IsFromMe: spec.fromMe, Content: "two\nlines"}
			broker.Publish(event)
			data, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			assertFrame(fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", spec.id, spec.kind, data))
		}
		time.Sleep(time.Second)
		assertFrame(": keepalive\n\n")
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("SSE handler leaked on context cancellation")
		}
		if got := activeEventSubscribers(broker); got != 0 {
			t.Fatalf("active subscriptions after SSE cancellation = %d", got)
		}
	})
}

func TestEventStreamReconnectsAtMaxDuration(t *testing.T) {
	previousMaxDuration := eventStreamMaxDuration
	eventStreamMaxDuration = 100 * time.Millisecond
	t.Cleanup(func() { eventStreamMaxDuration = previousMaxDuration })

	synctest.Test(t, func(t *testing.T) {
		broker := &liveEventBroker{}
		mux := newEventTestMux(eventRoutes{broker: broker})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := &eventStreamRecorder{httptest.NewRecorder(), make(chan string, 8)}
		done := make(chan struct{})
		go func() {
			mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/events/stream", nil))
			close(done)
		}()
		if frame := nextEventFrame(t, w); frame != ": connected\n\n" {
			t.Fatalf("unexpected SSE preamble: %q", frame)
		}
		time.Sleep(eventStreamMaxDuration - time.Millisecond)
		if got := activeEventSubscribers(broker); got != 1 {
			t.Fatalf("active subscriptions before SSE expiry = %d, want 1", got)
		}
		time.Sleep(time.Millisecond)
		if frame := nextEventFrame(t, w); frame != "event: reconnect\ndata: {\"reason\":\"max_duration\"}\n\n" {
			t.Fatalf("unexpected SSE reconnect frame: %q", frame)
		}
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("SSE handler did not return after the reconnect frame")
		}
		if got := activeEventSubscribers(broker); got != 0 {
			t.Fatalf("active subscriptions after SSE expiry = %d", got)
		}
	})
}

func TestEventSubscriberLimitAndReadOnlyRoutes(t *testing.T) {
	broker := &liveEventBroker{}
	mux := newEventTestMux(eventRoutes{broker: broker})
	readOnly := &settingsStore{s: settings{ReadOnly: true}}
	h := readOnlyGuard(readOnly, mux)
	for i := 0; i < maxEventSubscribers; i++ {
		ch, unsubscribe := broker.subscribe(liveEventFilter{})
		if ch == nil {
			t.Fatalf("subscription %d was refused", i)
		}
		t.Cleanup(unsubscribe)
	}
	for method, path := range map[string]string{http.MethodPost: "/api/events/wait", http.MethodGet: "/api/events/stream"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(`{}`)))
		if w.Code != http.StatusTooManyRequests || strings.TrimSpace(w.Body.String()) != `{"success":false,"message":"too many active event subscribers"}` {
			t.Fatalf("read-only request to %s returned %d: %s", path, w.Code, w.Body)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/send", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("read-only guard was disabled: %d", w.Code)
	}
}

func TestEventBrokerDropsOnlyForSlowSubscriber(t *testing.T) {
	broker := &liveEventBroker{}
	slow, cancelSlow := broker.subscribe(liveEventFilter{})
	defer cancelSlow()
	fast, cancelFast := broker.subscribe(liveEventFilter{})
	defer cancelFast()
	for i := 0; i < 65; i++ {
		want := liveMessageEvent{ID: fmt.Sprint(i)}
		broker.Publish(want)
		if got := <-fast; !reflect.DeepEqual(got, want) {
			t.Fatalf("fast subscriber got %+v, want %+v", got, want)
		}
	}
	if len(slow) != 64 {
		t.Fatalf("slow subscriber buffered %d events, want 64", len(slow))
	}
}

func TestEventRequestValidation(t *testing.T) {
	mux := newEventTestMux(eventRoutes{broker: &liveEventBroker{}})
	for _, body := range []string{
		`{"timeout_seconds":-1}`, `{"timeout_seconds":601}`, `{"debounce_seconds":-1}`, `{"debounce_seconds":301}`,
		`{"limit":-1}`, `{"limit":51}`, `{"after":"invalid"}`, `{} {}`, `{"chat_jids":[" "]}`,
		`{"chat_jids":[` + strings.Repeat(`"123@g.us",`, 50) + `"123@g.us"]}`,
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/events/wait", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("wait with %s returned %d: %s", body, w.Code, w.Body)
		}
	}
	for _, query := range []string{"chat_jid=", "chat_jid=" + strings.Repeat("123@g.us,", 50) + "123@g.us"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/events/stream?"+query, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("stream with %q returned %d", query, w.Code)
		}
	}
	for method, path := range map[string]string{http.MethodGet: "/api/events/wait", http.MethodHead: "/api/events/stream"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s returned %d", method, path, w.Code)
		}
	}
}
