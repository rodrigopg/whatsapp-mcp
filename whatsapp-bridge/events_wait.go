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

func (b *liveEventBroker) Publish(event liveMessageEvent, chatAliases ...string) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch, filter := range b.subscribers {
		if (event.IsFromMe && !filter.includeFromMe) ||
			(!filter.matchesChat(event.ChatJID) && !slices.ContainsFunc(chatAliases, filter.matchesChat)) {
			continue
		}
		select {
		case ch <- event:
		default: // This subscriber's buffer is full.
		}
	}
}

func publishLiveMessage(info types.MessageInfo, chatJID, chatName, sender, fullName, businessName, content, mediaType string) {
	bridgeLiveEvents.Publish(liveMessageEvent{
		ID: info.ID, ChatJID: chatJID, ChatName: chatName, Sender: sender,
		SenderName: cmp.Or(fullName, info.PushName, businessName), IsFromMe: info.IsFromMe,
		Timestamp: info.Timestamp.Format(time.RFC3339Nano), Content: content, MediaType: mediaType,
	}, info.Chat.ToNonAD().String()) // Keep matching the original JID if normalization learns a new alias.
}

// expandChatAliases uses the injected map when provided. Production reads the
// session database through the bridge's separate read-only SQLite connection.
func expandChatAliases(ctx context.Context, chatJIDs []string, client *whatsmeow.Client, mapping *sql.DB) []string {
	resolved := make([]string, 0, len(chatJIDs))
	if len(chatJIDs) == 0 {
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
	if client == nil || ctx.Err() != nil {
		return ""
	}
	if jid.Server == types.HiddenUserServer {
		if pn := resolveToPN(client, jid); pn.Server == types.DefaultUserServer {
			return pn.String()
		}
		return ""
	}
	if aliases := resolveContactJIDs(client, jid.User); len(aliases) > 1 {
		return aliases[1]
	}
	// A suffix-only match also returns a different PN. It cannot establish
	// that the LID belongs to this chat.
	if ctx.Err() == nil {
		if aliases := resolvePhoneToJIDs(jid.User); len(aliases) == 2 {
			return aliases[1]
		}
	}
	return ""
}

type eventWaitRequest struct {
	ChatJIDs        []string `json:"chat_jids"`
	After           string   `json:"after"`
	AfterMessageID  string   `json:"after_message_id"`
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
	if len(req.ChatJIDs) > maxEventChats || req.TimeoutSeconds < 0 || req.TimeoutSeconds > 3600 ||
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
	ch, unsubscribe := e.broker.subscribe(filter)
	if ch == nil {
		eventError(w, http.StatusTooManyRequests, "too many active event subscribers")
		return
	}
	defer unsubscribe()

	// A message committed during the query may appear in both sources. The
	// subscription is already listening, so all we need to do is deduplicate.
	messages := make([]liveMessageEvent, 0, req.Limit)
	if req.After != "" && ctx.Err() == nil {
		var err error
		messages, err = catchUpEvents(ctx, e.messages, filter, after, req.AfterMessageID, req.Limit)
		if r.Context().Err() != nil {
			return
		}
		if err != nil && ctx.Err() == nil {
			log.Print("events: could not read message catch-up")
			eventError(w, http.StatusInternalServerError, "could not read message history")
			return
		}
	}
	messages = waitForLiveEvents(ctx, ch, messages, after, req)
	if r.Context().Err() != nil {
		return
	}
	status := "matched"
	if len(messages) == 0 {
		status = "timeout"
	}
	writeJSON(w, eventWaitResponse{
		Success: true, Status: status, TimedOut: status == "timeout",
		ResolvedChatJIDs: filter.chatJIDs, Messages: messages,
	})
}

func catchUpEvents(ctx context.Context, db *sql.DB, filter liveEventFilter, after time.Time, afterID string, limit int) ([]liveMessageEvent, error) {
	query := `SELECT m.id, m.chat_jid, COALESCE(c.name, ''), COALESCE(m.sender, ''),
		COALESCE(NULLIF(s.full_name, ''), NULLIF(s.push_name, ''), s.business_name, ''),
		COALESCE(m.is_from_me, 0), m.timestamp, COALESCE(m.content, ''), COALESCE(m.media_type, '')
		FROM messages m JOIN chats c ON c.jid = m.chat_jid
		LEFT JOIN senders s ON s.jid = CASE WHEN instr(m.sender, '@') = 0
			THEN m.sender || '@s.whatsapp.net' ELSE m.sender END
		WHERE `
	args := []any{after.Format(time.RFC3339Nano)}
	if afterID == "" {
		query += "julianday(m.timestamp) > julianday(?)"
	} else {
		query += "julianday(m.timestamp) >= julianday(?) AND m.id <> ?"
		args = append(args, afterID)
	}
	if !filter.includeFromMe {
		query += " AND m.is_from_me = 0"
	}
	if n := len(filter.chatJIDs); n > 0 {
		query += " AND m.chat_jid IN (?" + strings.Repeat(",?", n-1) + ")"
		for _, jid := range filter.chatJIDs {
			args = append(args, jid)
		}
	}
	query += " ORDER BY julianday(m.timestamp), m.rowid LIMIT ?"
	rows, err := db.QueryContext(ctx, query, append(args, limit)...)
	messages := make([]liveMessageEvent, 0, limit)
	if err != nil {
		return messages, err
	}
	defer rows.Close()
	for rows.Next() {
		var event liveMessageEvent
		var timestamp time.Time
		if err := rows.Scan(&event.ID, &event.ChatJID, &event.ChatName, &event.Sender, &event.SenderName,
			&event.IsFromMe, &timestamp, &event.Content, &event.MediaType); err != nil {
			return messages, err
		}
		event.Timestamp = timestamp.Format(time.RFC3339Nano)
		messages = append(messages, event)
	}
	return messages, rows.Err()
}

func waitForLiveEvents(ctx context.Context, ch <-chan liveMessageEvent, messages []liveMessageEvent, after time.Time, req eventWaitRequest) []liveMessageEvent {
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
			if seen[key] || (req.AfterMessageID != "" && event.ID == req.AfterMessageID) {
				continue
			}
			if req.After != "" {
				at, err := time.Parse(time.RFC3339Nano, event.Timestamp)
				if err != nil || at.Before(after) || (req.AfterMessageID == "" && at.Equal(after)) {
					continue
				}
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
	// Bound a blocked socket write without imposing a lifetime on the stream.
	err := controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	if _, err := io.WriteString(w, frame); err != nil || controller.Flush() != nil {
		return false
	}
	return err != nil || controller.SetWriteDeadline(time.Time{}) == nil
}
