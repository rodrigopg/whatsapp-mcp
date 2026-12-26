package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const (
	maxEventSubscribers = 64
	eventBufferSize     = 64
	maxEventChats       = 50
	eventWriteTimeout   = 10 * time.Second
)

type liveMessageEvent struct {
	ID         string `json:"id"`
	ChatJID    string `json:"chat_jid"`
	ChatName   string `json:"chat_name,omitempty"`
	Sender     string `json:"sender"`
	SenderName string `json:"sender_name,omitempty"`
	IsFromMe   bool   `json:"is_from_me"`
	Timestamp  string `json:"timestamp"`
	Content    string `json:"content"`
	MediaType  string `json:"media_type"`
	aliasJIDs  []string
}

type liveEventFilter struct {
	chatJIDs      []string // sorted, owned by the request
	includeFromMe bool
}

func (f liveEventFilter) matchesChat(jid string) bool {
	_, matches := slices.BinarySearch(f.chatJIDs, jid)
	return len(f.chatJIDs) == 0 || matches
}

type liveEventBroker struct {
	mu          sync.RWMutex
	subscribers map[chan liveMessageEvent]liveEventFilter
}

var bridgeLiveEvents liveEventBroker
var eventStreamMaxDuration = time.Hour

func (b *liveEventBroker) subscribe(filter liveEventFilter) (<-chan liveMessageEvent, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subscribers) >= maxEventSubscribers {
		return nil, nil
	}
	ch := make(chan liveMessageEvent, eventBufferSize)
	if b.subscribers == nil {
		b.subscribers = make(map[chan liveMessageEvent]liveEventFilter)
	}
	b.subscribers[ch] = filter
	return ch, func() {
		b.mu.Lock()
		delete(b.subscribers, ch)
		b.mu.Unlock()
	}
}

func (b *liveEventBroker) Publish(event liveMessageEvent) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch, filter := range b.subscribers {
		if (event.IsFromMe && !filter.includeFromMe) ||
			(!filter.matchesChat(event.ChatJID) && !slices.ContainsFunc(event.aliasJIDs, filter.matchesChat)) {
			continue
		}
		select {
		case ch <- event:
		default: // This subscriber's buffer is full.
		}
	}
}

func messageChatAliases(source types.MessageSource, chatJID string) []string {
	aliases := []string{chatJID, source.Chat.ToNonAD().String()}
	if source.Chat.Server == types.DefaultUserServer || source.Chat.Server == types.HiddenUserServer {
		peers := []types.JID{source.Sender, source.SenderAlt}
		if source.IsFromMe {
			peers = []types.JID{source.RecipientAlt}
		}
		for _, peer := range peers {
			if !peer.IsEmpty() {
				aliases = append(aliases, peer.ToNonAD().String())
			}
		}
	}
	return aliases
}

// expandChatAliases uses the injected map when provided. Production reads the
// session database through the bridge's separate read-only SQLite connection.
func expandChatAliases(ctx context.Context, chatJIDs []string, client *whatsmeow.Client, mapping *sql.DB) []string {
	resolved := make([]string, 0, len(chatJIDs))
	if len(chatJIDs) == 0 || ctx.Err() != nil {
		return resolved
	}
	if mapping == nil {
		db, err := openStoreDBReadOnly()
		if err == nil {
			mapping = db
			defer db.Close()
		} else {
			log.Print("events: could not open chat alias database")
		}
	}
	seen := make(map[string]bool, len(chatJIDs))
	for _, raw := range chatJIDs {
		if ctx.Err() != nil {
			break
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var jid types.JID
		var err error
		if strings.Contains(raw, "@") {
			jid, err = types.ParseJID(raw)
		} else {
			jid = types.NewJID(normalizePhone(raw), types.DefaultUserServer)
		}
		if err != nil || jid.User == "" || (jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
			resolved = append(resolved, raw)
			continue
		}
		jid = jid.ToNonAD()
		if seen[jid.String()] {
			continue
		}
		seen[jid.String()] = true
		resolved = append(resolved, jid.String())
		if alias := eventChatAlias(ctx, jid, client, mapping); alias != "" {
			seen[alias] = true
			resolved = append(resolved, alias)
		}
	}
	slices.Sort(resolved)
	return slices.Compact(resolved)
}

func eventChatAlias(ctx context.Context, jid types.JID, client *whatsmeow.Client, mapping *sql.DB) string {
	if mapping != nil {
		query, server := "SELECT lid FROM whatsmeow_lid_map WHERE pn = ?", types.HiddenUserServer
		if jid.Server == types.HiddenUserServer {
			query, server = "SELECT pn FROM whatsmeow_lid_map WHERE lid = ?", types.DefaultUserServer
		}
		var user string
		err := mapping.QueryRowContext(ctx, query, jid.User).Scan(&user)
		if err == nil && user != "" {
			return types.NewJID(user, server).String()
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			log.Print("events: could not read chat alias database")
		}
	}
	if client == nil || client.Store == nil || client.Store.LIDs == nil || ctx.Err() != nil {
		return ""
	}
	var alias types.JID
	var err error
	if jid.Server == types.HiddenUserServer {
		alias, err = client.Store.LIDs.GetPNForLID(ctx, jid)
	} else {
		alias, err = client.Store.LIDs.GetLIDForPN(ctx, jid)
	}
	if err == nil && !alias.IsEmpty() {
		return alias.ToNonAD().String()
	}
	return ""
}

type eventWaitRequest struct {
	ChatJIDs        []string `json:"chat_jids"`
	After           string   `json:"after"`
	AfterMessageID  string   `json:"after_message_id"`
	AfterChatJID    string   `json:"after_chat_jid"`
	DebounceSeconds int      `json:"debounce_seconds"`
	TimeoutSeconds  int      `json:"timeout_seconds"`
	IncludeFromMe   bool     `json:"include_from_me"`
	Limit           int      `json:"limit"`
}

type eventWaitResponse struct {
	Success          bool               `json:"success"`
	Status           string             `json:"status"`
	TimedOut         bool               `json:"timed_out"`
	ResolvedChatJIDs []string           `json:"resolved_chat_jids"`
	Messages         []liveMessageEvent `json:"messages"`
}

type eventRoutes struct {
	broker    *liveEventBroker
	messages  *sql.DB
	client    *whatsmeow.Client
	mapping   *sql.DB // optional test database for LID/PN lookups
	keepalive time.Duration
}

func registerEventRoutes(mux *http.ServeMux, routes eventRoutes) {
	mux.HandleFunc("/api/events/wait", routes.wait)
	mux.HandleFunc("/api/events/stream", routes.stream)
}

func eventError(w http.ResponseWriter, status int, message string) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(eventWriteTimeout))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, SendMessageResponse{Success: false, Message: message})
}

func (e eventRoutes) wait(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		eventError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req eventWaitRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := dec.Decode(&req); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		eventError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.ChatJIDs) > maxEventChats || req.TimeoutSeconds < 0 || req.TimeoutSeconds > 600 ||
		req.DebounceSeconds < 0 || req.DebounceSeconds > 300 || req.Limit < 0 || req.Limit > 50 {
		eventError(w, http.StatusBadRequest, "event request limits exceeded")
		return
	}
	var after time.Time
	if req.After != "" {
		var err error
		after, err = parseISODate(req.After)
		if err != nil {
			eventError(w, http.StatusBadRequest, "invalid after timestamp")
			return
		}
	}
	req.Limit = cmp.Or(req.Limit, 20)
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(cmp.Or(req.TimeoutSeconds, 60))*time.Second)
	defer cancel()
	filter := liveEventFilter{expandChatAliases(ctx, req.ChatJIDs, e.client, e.mapping), req.IncludeFromMe}
	if r.Context().Err() != nil {
		return
	}
	if len(req.ChatJIDs) > 0 && len(filter.chatJIDs) == 0 && ctx.Err() == nil {
		eventError(w, http.StatusBadRequest, "chat_jids must include a chat")
		return
	}
	messages := make([]liveMessageEvent, 0, req.Limit)
	if ctx.Err() == nil {
		ch, unsubscribe := e.broker.subscribe(filter)
		if ch == nil {
			eventError(w, http.StatusTooManyRequests, "too many active event subscribers")
			return
		}
		defer unsubscribe()

		// A message committed during catch-up may appear in both sources.
		cursor, err := findEventCursor(ctx, e.messages, filter.chatJIDs, after, req)
		if err == nil && cursor.active() {
			messages, err = catchUpEvents(ctx, e.messages, filter, cursor, req.Limit)
		}
		if r.Context().Err() != nil {
			return
		}
		if err != nil && ctx.Err() == nil {
			log.Print("events: could not read message catch-up")
			unsubscribe()
			eventError(w, http.StatusInternalServerError, "could not read message history")
			return
		}
		messages = waitForLiveEvents(ctx, ch, messages, cursor, req)
		unsubscribe()
	}
	if r.Context().Err() != nil {
		return
	}
	status := "matched"
	if len(messages) == 0 {
		status = "timeout"
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(eventWriteTimeout))
	writeJSON(w, eventWaitResponse{
		Success: true, Status: status, TimedOut: status == "timeout",
		ResolvedChatJIDs: filter.chatJIDs, Messages: messages,
	})
}

const messageEventSelect = `SELECT m.id, m.chat_jid, COALESCE(c.name, ''), COALESCE(m.sender, ''),
		COALESCE(NULLIF(s.full_name, ''), NULLIF(s.push_name, ''), s.business_name, ''),
		COALESCE(m.is_from_me, 0), m.timestamp, COALESCE(m.content, ''), COALESCE(m.media_type, '')
		FROM messages m JOIN chats c ON c.jid = m.chat_jid
		LEFT JOIN senders s ON s.jid = CASE WHEN instr(m.sender, '@') = 0
			THEN m.sender || '@s.whatsapp.net' ELSE m.sender END`

const messageEventOrder = `julianday(m.timestamp) ASC, m.chat_jid ASC, m.id ASC`

func scanMessageEvent(row interface{ Scan(...any) error }, event *liveMessageEvent) error {
	var timestamp time.Time
	if err := row.Scan(&event.ID, &event.ChatJID, &event.ChatName, &event.Sender, &event.SenderName,
		&event.IsFromMe, &timestamp, &event.Content, &event.MediaType); err != nil {
		return err
	}
	event.Timestamp = timestamp.Format(time.RFC3339Nano)
	return nil
}

func eventChatScope(query string, args []any, chatJIDs []string) (string, []any) {
	if n := len(chatJIDs); n > 0 {
		query += " AND m.chat_jid IN (?" + strings.Repeat(",?", n-1) + ")"
		for _, jid := range chatJIDs {
			args = append(args, jid)
		}
	}
	return query, args
}

type eventCursor struct {
	at          time.Time
	hasAfter    bool
	day         float64
	chatJID, id string
}

func (c eventCursor) active() bool { return c.hasAfter || c.id != "" }

func findEventCursor(ctx context.Context, db *sql.DB, chatJIDs []string, after time.Time, req eventWaitRequest) (eventCursor, error) {
	fallback := eventCursor{at: after, hasAfter: req.After != ""}
	if req.AfterMessageID == "" {
		return fallback, nil
	}
	query, args := eventChatScope(`SELECT julianday(m.timestamp), m.timestamp, m.chat_jid, m.id
		FROM messages m WHERE m.id = ? AND julianday(m.timestamp) IS NOT NULL`, []any{req.AfterMessageID}, chatJIDs)
	if req.AfterChatJID != "" {
		query += " AND m.chat_jid = ?"
		args = append(args, req.AfterChatJID)
	}
	query += " ORDER BY "
	if req.AfterChatJID == "" && fallback.hasAfter {
		// Prefer the supplied timestamp when this ID occurs in more than one chat.
		query += "(julianday(m.timestamp) = julianday(?)) DESC, "
		args = append(args, after.Format(time.RFC3339Nano))
	}
	var cursor eventCursor
	err := db.QueryRowContext(ctx, query+messageEventOrder+" LIMIT 1", args...).Scan(&cursor.day, &cursor.at, &cursor.chatJID, &cursor.id)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	return cursor, err
}

func catchUpEvents(ctx context.Context, db *sql.DB, filter liveEventFilter, cursor eventCursor, limit int) ([]liveMessageEvent, error) {
	query := messageEventSelect + " WHERE "
	var args []any
	if cursor.id != "" {
		query += `(julianday(m.timestamp) > ? OR (julianday(m.timestamp) = ? AND (m.chat_jid > ? OR (m.chat_jid = ? AND m.id > ?))))`
		args = []any{cursor.day, cursor.day, cursor.chatJID, cursor.chatJID, cursor.id}
	} else {
		query += "julianday(m.timestamp) > julianday(?)"
		args = []any{cursor.at.Format(time.RFC3339Nano)}
	}
	if !filter.includeFromMe {
		query += " AND m.is_from_me = 0"
	}
	query, args = eventChatScope(query, args, filter.chatJIDs)
	query += " ORDER BY " + messageEventOrder + " LIMIT ?"
	rows, err := db.QueryContext(ctx, query, append(args, limit)...)
	messages := make([]liveMessageEvent, 0, limit)
	if err != nil {
		return messages, err
	}
	defer rows.Close()
	for rows.Next() {
		var event liveMessageEvent
		if err := scanMessageEvent(rows, &event); err != nil {
			return messages, err
		}
		messages = append(messages, event)
	}
	return messages, rows.Err()
}

func (c eventCursor) precedes(event liveMessageEvent) bool {
	if !c.active() {
		return true
	}
	at, err := time.Parse(time.RFC3339Nano, event.Timestamp)
	if err != nil {
		return false
	}
	// SQLite compares timestamps at millisecond precision.
	if order := at.Round(time.Millisecond).Compare(c.at.Round(time.Millisecond)); order != 0 {
		return order > 0
	}
	return c.id != "" && (event.ChatJID > c.chatJID || (event.ChatJID == c.chatJID && event.ID > c.id))
}

func waitForLiveEvents(ctx context.Context, ch <-chan liveMessageEvent, messages []liveMessageEvent, cursor eventCursor, req eventWaitRequest) []liveMessageEvent {
	if len(messages) == req.Limit || (len(messages) > 0 && req.DebounceSeconds == 0) {
		return messages
	}
	seen := make(map[[2]string]bool, req.Limit)
	for _, event := range messages {
		seen[[2]string{event.ChatJID, event.ID}] = true
	}
	var timer *time.Timer
	var quiet <-chan time.Time
	debounce := time.Duration(req.DebounceSeconds) * time.Second
	if debounce > 0 {
		timer = time.NewTimer(debounce)
		defer timer.Stop()
		if len(messages) > 0 {
			quiet = timer.C
		} else {
			timer.Stop() // Start the debounce window with the first match.
		}
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return messages
		case <-quiet:
			return messages
		case event := <-ch:
			key := [2]string{event.ChatJID, event.ID}
			if seen[key] || !cursor.precedes(event) {
				continue
			}
			seen[key] = true
			messages = append(messages, event)
			if len(messages) == req.Limit || debounce == 0 {
				return messages
			}
			timer.Reset(debounce)
			quiet = timer.C
		}
	}
	return messages
}

var sseIDReplacer = strings.NewReplacer("\r", "", "\n", "", "\x00", "")

func (e eventRoutes) stream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		eventError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		eventError(w, http.StatusBadRequest, "invalid query parameters")
		return
	}
	var chatJIDs []string
	for _, value := range params["chat_jid"] {
		chatJIDs = append(chatJIDs, strings.Split(value, ",")...)
	}
	if len(chatJIDs) > maxEventChats {
		eventError(w, http.StatusBadRequest, "too many chat_jid values")
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		eventError(w, http.StatusInternalServerError, "streaming unavailable")
		return
	}
	ctx := r.Context()
	fromMe := params.Get("include_from_me")
	filter := liveEventFilter{expandChatAliases(ctx, chatJIDs, e.client, e.mapping), fromMe == "true" || fromMe == "1"}
	if ctx.Err() != nil {
		return
	}
	if len(chatJIDs) > 0 && len(filter.chatJIDs) == 0 {
		eventError(w, http.StatusBadRequest, "chat_jid must include a chat")
		return
	}
	ch, unsubscribe := e.broker.subscribe(filter)
	if ch == nil {
		eventError(w, http.StatusTooManyRequests, "too many active event subscribers")
		return
	}
	defer unsubscribe()

	lifetime := time.NewTimer(eventStreamMaxDuration)
	defer lifetime.Stop()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	if !writeEventFrame(w, controller, ": connected\n\n") {
		return
	}
	ticker := time.NewTicker(cmp.Or(e.keepalive, 25*time.Second))
	defer ticker.Stop()
	for ctx.Err() == nil {
		var frame string
		select {
		case <-ctx.Done():
			return
		case <-lifetime.C:
			unsubscribe()
			writeEventFrame(w, controller, "event: reconnect\ndata: {\"reason\":\"max_duration\"}\n\n")
			return
		case <-ticker.C:
			frame = ": keepalive\n\n"
		case event := <-ch:
			name := "message.received"
			if event.IsFromMe {
				name = "message.sent"
			}
			data, marshalErr := json.Marshal(event)
			if marshalErr != nil {
				return
			}
			frame = fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", sseIDReplacer.Replace(event.ID), name, data)
		}
		if !writeEventFrame(w, controller, frame) {
			return
		}
	}
}

func writeEventFrame(w http.ResponseWriter, controller *http.ResponseController, frame string) bool {
	// Bound each socket write independently of the stream lifetime.
	err := controller.SetWriteDeadline(time.Now().Add(eventWriteTimeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	if _, err := io.WriteString(w, frame); err != nil || controller.Flush() != nil {
		return false
	}
	return err != nil || controller.SetWriteDeadline(time.Time{}) == nil
}
