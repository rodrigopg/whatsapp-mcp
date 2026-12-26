//go:build sqlite_fts5 || fts5

package main

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// indexAll stops the background indexer and indexes everything that is waiting.
func indexAll(t *testing.T, s *MessageStore) {
	t.Helper()
	if s.indexCancel != nil {
		s.indexCancel()
		<-s.indexDone
	}
	for {
		n, err := indexMessageBatch(context.Background(), s.db)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	checkMessageIndex(t, s)
}

func checkMessageIndex(t *testing.T, s *MessageStore) {
	t.Helper()
	mustExec(t, s, `INSERT INTO messages_trigram(messages_trigram) VALUES ('integrity-check')`)
	if n := countRows(t, s, `SELECT COUNT(*) FROM (SELECT rowid FROM messages_trigram
		EXCEPT SELECT rowid FROM messages WHERE content <> '')`); n != 0 {
		t.Fatalf("index has %d rows without a message", n)
	}
}

func searchMessageIDs(t *testing.T, db *sql.DB, req MessagesRequest, useIndex bool) []string {
	t.Helper()
	match := ""
	if useIndex {
		match = trigramQuery(*req.Query)
	}
	got, err := listMessagesWithSearch(db, req, match)
	if err != nil {
		t.Fatalf("search %q, index %v: %v", *req.Query, useIndex, err)
	}
	return readIDs(got.Messages)
}

// indexCandidates counts the rows the index leaves for LIKE to check.
func indexCandidates(t *testing.T, s *MessageStore, query string) int {
	t.Helper()
	return countRows(t, s, `SELECT COUNT(*) FROM messages_trigram WHERE messages_trigram MATCH ?`, trigramQuery(query))
}

func openSearchDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := openUnaccentMessagesDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

var searchContents = []string{
	"CAFÉ São ộ Привет", "cafeteria em São Paulo", "teria", `alpha OR "beta"`, "alpha", "NEAR alpha beta 2",
	"alphabet", "100% sure", "100 percent", "snake_case name", "snakeXcase", "привет большой мировой",
	"мировой привет", "прив😀мир", "прив-мир", "ПРИВЕТ", "straße STRASSE", "İstanbul ISTANBUL ıstanbul",
	"cafe\u0301 decomposed", "Ⅻ3456", "日本語のテキスト", "a", "ab", "", "  spaces  here ", "line\nbreak", `back\slash`,
	"it's", "ſtem ςσΣ", "K kelvin", "before\x00after", "bad\xffbyte", "\u0301", "가나다 한국어", "ﬁne ﬁle",
}

// Search must return exactly what plain LIKE returns, whatever the query and whether or not the rows are indexed.
func TestIndexedSearchEqualsLIKE(t *testing.T) {
	s := setupChatStore(t)
	chat := "111@s.whatsapp.net"
	seedChatWithLastMessage(t, s.db, chat, "Test", "first", "111", false, ts("2026-10-01T08:00:00Z"))
	s.indexCancel()
	<-s.indexDone
	for i, content := range searchContents {
		id := string(rune('A' + i))
		readMessage(t, s.db, chat, id, "111", "2026-10-01T08:00:00Z", false)
		mustExec(t, s, `UPDATE messages SET content = ? WHERE id = ?`, content, id)
	}
	queries := []string{"teria", "%", "_", "%%%", "sao", "são p", "ca%ria", "al_ha", "___", "a%", "%lph%bet", `"`, `""`, "*",
		"content:alpha", "NEAR(alpha beta, 2)", "alpha*", "alpha NOT beta", "alpha beta", "e\u0301", "\u0301", "\u0301\u0301\u0301", " ", "   ", "\xff", "d\xffb"}
	for _, content := range searchContents {
		runes := []rune(content)
		for from := range runes {
			for _, n := range []int{1, 2, 3, 4, 7, len(runes)} {
				if from+n <= len(runes) {
					sub := string(runes[from : from+n])
					queries = append(queries, sub, strings.ToUpper(sub), strings.ToLower(sub))
				}
			}
		}
	}
	db := openSearchDB(t)
	compare := func(state string) {
		t.Helper()
		for _, query := range queries {
			if query == "" {
				continue
			}
			req := MessagesRequest{Query: &query, Limit: 100}
			want, got := searchMessageIDs(t, db, req, false), searchMessageIDs(t, db, req, true)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s, query %q: got %v, LIKE gives %v", state, query, got, want)
			}
		}
	}
	compare("nothing indexed")
	indexAll(t, s)
	compare("indexed")
	if got := indexCandidates(t, s, "teria"); got != 2 {
		t.Fatalf("index leaves %d candidates for teria, want 2", got)
	}
	mustExec(t, s, `UPDATE messages SET content = 'moved teria' WHERE id IN ('A', 'E')`)
	mustExec(t, s, `UPDATE messages SET content = 'gone' WHERE id = 'B'`)
	mustExec(t, s, `DELETE FROM messages WHERE id = 'C'`)
	compare("changed since indexing")
	indexAll(t, s)
	compare("indexed again")
}

func TestIndexedSearchFiltersAndPagination(t *testing.T) {
	s := setupChatStore(t)
	chat := "111@s.whatsapp.net"
	seedChatWithLastMessage(t, s.db, chat, "Test", "café", "111", false, ts("2026-10-01T08:00:00Z"))
	for _, id := range []string{"second", "third"} {
		readMessage(t, s.db, chat, id, "111", "2026-10-01T05:00:00-03:00", false)
		mustExec(t, s, `UPDATE messages SET content = 'café' WHERE id = ?`, id)
	}
	seedChatWithLastMessage(t, s.db, "222@s.whatsapp.net", "Other", "café", "111", false, ts("2026-10-01T08:00:00Z"))
	readMessage(t, s.db, chat, "wrong-sender", "222", "2026-10-01T08:00:00Z", false)
	mustExec(t, s, `UPDATE messages SET content = 'café' WHERE id = 'wrong-sender'`)
	indexAll(t, s)
	db := openSearchDB(t)
	req := MessagesRequest{Query: strp("cafe"), ChatJID: &chat, SenderPhoneNumber: strp("+111"),
		After: strp("2026-10-01T07:59:00Z"), Before: strp("2026-10-01T08:01:00Z"), Limit: 1, Page: 1}
	if got := searchMessageIDs(t, db, req, true); !reflect.DeepEqual(got, []string{"second"}) {
		t.Fatalf("second page = %v", got)
	}
	req.After = strp("2026-10-01T08:00:00Z")
	if got := searchMessageIDs(t, db, req, true); len(got) != 0 {
		t.Fatalf("outside the dates = %v", got)
	}
}

func TestIndexFollowsTranscriptionMergeAndDelete(t *testing.T) {
	s := setupChatStore(t)
	seedLIDPair(t, s)
	indexAll(t, s)
	if err := mergeLIDChat(s.db, testLID, testPN); err != nil {
		t.Fatal(err)
	}
	indexAll(t, s)
	if n := indexCandidates(t, s, "transcribed"); n != 1 {
		t.Fatalf("after merge: %d candidates", n)
	}
	mustExec(t, s, `UPDATE messages SET content = 'new transcript café' WHERE id = 'm1'`)
	indexAll(t, s)
	if old, now := indexCandidates(t, s, "transcribed"), indexCandidates(t, s, "transcript cafe"); old != 0 || now != 1 {
		t.Fatalf("after transcription: %d old, %d new candidates", old, now)
	}
	if err := forgetChatLocally(s.db, testPN); err != nil {
		t.Fatal(err)
	}
	indexAll(t, s)
	if n := indexCandidates(t, s, "transcript"); n != 0 {
		t.Fatalf("after delete: %d candidates", n)
	}
}

// The background indexer picks up existing history in batches and continues after a restart.
func TestMessageIndexBatchesAndResume(t *testing.T) {
	s := setupChatStore(t)
	indexAll(t, s)
	mustExec(t, s, `DROP TRIGGER messages_to_index_insert; DROP TRIGGER messages_to_index_update; DROP TRIGGER messages_to_index_delete;
		DROP TABLE messages_to_index; DROP TABLE messages_trigram;
		CREATE TABLE messages_fts (content);
		CREATE TRIGGER messages_fts_insert AFTER INSERT ON messages BEGIN INSERT INTO messages_fts VALUES (new.content); END;`)
	mustExec(t, s, `INSERT INTO chats(jid, name) VALUES ('111@s.whatsapp.net', 'Test')`)
	mustExec(t, s, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < ?)
		INSERT INTO messages(id, chat_jid, sender, content, timestamp, is_from_me)
		SELECT 'm' || x, '111@s.whatsapp.net', '111', 'café old', '2026-10-01 08:00:00+00:00', 0 FROM n`, messageIndexBatchSize+3)
	if available, err := initMessageIndex(s.db); err != nil || !available {
		t.Fatalf("init = %v, %v", available, err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'messages_fts%'`); n != 0 {
		t.Fatalf("%d objects of the old index are left", n)
	}
	if n, err := indexMessageBatch(context.Background(), s.db); err != nil || n != messageIndexBatchSize {
		t.Fatalf("first batch = %d, %v", n, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	deadline := time.Now().Add(10 * time.Second)
	for countRows(t, s, `SELECT COUNT(*) FROM messages_to_index`) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("background indexer did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	checkMessageIndex(t, s)
	if n := indexCandidates(t, s, "cafe"); n != messageIndexBatchSize+3 {
		t.Fatalf("indexed %d rows", n)
	}
}

func TestIndexSkippedForTooManyCandidates(t *testing.T) {
	s := setupChatStore(t)
	indexAll(t, s)
	mustExec(t, s, `INSERT INTO chats(jid, name) VALUES ('111@s.whatsapp.net', 'Test')`)
	add := func(from, to int) {
		mustExec(t, s, `WITH RECURSIVE n(x) AS (VALUES(?) UNION ALL SELECT x+1 FROM n WHERE x < ?)
			INSERT INTO messages(id, chat_jid, sender, content, timestamp, is_from_me)
			SELECT 'm' || x, '111@s.whatsapp.net', '111', 'common', '2026-10-01 08:00:00+00:00', 0 FROM n`, from, to)
	}
	check := func(query string, want bool) {
		t.Helper()
		if narrows, err := messageIndexNarrows(s.db, trigramQuery(query)); err != nil || narrows != want {
			t.Fatalf("index narrows %q = %v, %v; want %v", query, narrows, err, want)
		}
	}
	add(1, messageIndexMaxCandidates)
	check("absent", true)
	add(messageIndexMaxCandidates+1, messageIndexMaxCandidates+1)
	check("absent", false) // everything is still waiting to be indexed
	indexAll(t, s)
	check("absent", true)
	check("common", false)
}

// A bridge without FTS5 can write to the database as is, and the index catches up on return.
func TestBinaryWithoutFTS5KeepsWorking(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "untagged.test")
	cmd := exec.Command("go", "test", "-c", "-tags=", "-o", binary, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile untagged tests: %v\n%s", err, out)
	}
	s := setupChatStore(t)
	seedChatWithLastMessage(t, s.db, "111@s.whatsapp.net", "Test", "obsolete", "111", false, ts("2026-10-01T08:00:00Z"))
	indexAll(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(binary, "-test.run=^TestSearchWithoutFTS5$", "-test.v")
	cmd.Env = append(os.Environ(), "WA_FTS_TEST_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestSearchWithoutFTS5") {
		t.Fatalf("untagged database reopen: %v\n%s", err, out)
	}
	s, err = NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := openSearchDB(t)
	for query, want := range map[string][]string{"obsolete": {}, "transcribed cafe": {"msg1"}, "cafe": {"late", "msg1"}} {
		if got := searchMessageIDs(t, db, MessagesRequest{Query: &query}, true); !reflect.DeepEqual(got, want) {
			t.Fatalf("before catching up, %q = %v, want %v", query, got, want)
		}
	}
	indexAll(t, s)
	if old, now := indexCandidates(t, s, "obsolete"), indexCandidates(t, s, "cafe"); old != 0 || now != 2 {
		t.Fatalf("after catching up: %d old, %d new candidates", old, now)
	}
}

func BenchmarkMessageSearch(b *testing.B) {
	b.Chdir(b.TempDir())
	s, err := NewMessageStore()
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	s.indexCancel()
	<-s.indexDone
	if _, err := s.db.Exec(`INSERT INTO chats(jid, name) VALUES ('111@s.whatsapp.net', 'Test');
		WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < 100000)
		INSERT INTO messages(id, chat_jid, sender, content, timestamp, is_from_me) SELECT x, '111@s.whatsapp.net', '111',
			'Hello café São Привет. Meeting notes and audio transcription. Please review the schedule for tomorrow, confirm the document and reply with your changes. Message number ' || x,
			'2026-10-01 08:00:00+00:00', 0 FROM n`); err != nil {
		b.Fatal(err)
	}
	start, longest := time.Now(), time.Duration(0)
	for {
		batch := time.Now()
		n, err := indexMessageBatch(context.Background(), s.db)
		if err != nil {
			b.Fatal(err)
		}
		longest = max(longest, time.Since(batch))
		if n == 0 {
			break
		}
	}
	b.Logf("indexed 100000 messages in %v, longest batch %v", time.Since(start), longest)
	db, err := openUnaccentMessagesDB()
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	for _, bm := range []struct{ name, query string }{{"rare", "number 77777"}, {"every", "cafe"}, {"absent", "nowhere"}, {"short", "zq"}} {
		b.Run(bm.name+"/like", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := listMessagesWithSearch(db, MessagesRequest{Query: &bm.query}, ""); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(bm.name+"/index", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := listMessages(db, MessagesRequest{Query: &bm.query}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
