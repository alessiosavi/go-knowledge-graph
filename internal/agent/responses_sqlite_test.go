package agent

import (
	"bytes"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

func TestResponsesStateJourneyJ7SQLiteRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	open := func() *conversation.SQLite {
		t.Helper()
		db, err := conversation.OpenSQLite(t.Context(), conversation.SQLiteOptions{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}

	db := open()
	before, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2,
		contentReply("The first answer."), contentReply("The second answer."), contentReply("The third answer."))
	before.SetConversationStore(conversation.NewCache(db, 64, 1<<20))
	original := responseStateHTTP(before)
	var ids []string
	var thirdResponse []byte
	for i, input := range []string{"First question.", "Second question.", "Third question."} {
		parent := ""
		if i > 0 {
			parent = `,"previous_response_id":"` + ids[i-1] + `"`
		}
		w := doReq(t, original, http.MethodPost, responseTestPath, `{"input":"`+input+`","domain":"catalog"`+parent+`}`, nil)
		ids = append(ids, responseID(t, checkResponse(t, w)))
		thirdResponse = bytes.Clone(w.Body.Bytes())
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	after, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("Continued after restart."))
	after.SetConversationStore(conversation.NewCache(open(), 64, 1<<20))
	handler := responseStateHTTP(after)
	previous := ids[len(ids)-1]
	got := doReq(t, handler, http.MethodGet, responseTestPath+"/"+previous, "", nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), thirdResponse) {
		t.Fatalf("GET after restart = %d %s", got.Code, got.Body)
	}
	w := doReq(t, handler, http.MethodPost, responseTestPath,
		`{"input":"Fourth question.","domain":"catalog","previous_response_id":"`+previous+`"}`, nil)
	fourth := checkResponse(t, w)
	ids = append(ids, responseID(t, fourth))
	if string(fourth["previous_response_id"]) != `"`+previous+`"` || fourth["stored"] != nil {
		t.Fatalf("continuation after restart = %s", w.Body)
	}
	stub.srv.Close()
	if len(stub.requests) != 1 {
		t.Fatalf("got %d model requests, want one", len(stub.requests))
	}
	prompt := requestMessages(t, stub.requests[0])[1]["content"].(string)
	for _, text := range []string{"First question.", "The second answer.", "Third question.", "Fourth question."} {
		if !strings.Contains(prompt, text) {
			t.Fatalf("reopened conversation lost %q", text)
		}
	}

	w = doReq(t, handler, http.MethodDelete, responseTestPath+"/"+previous, "", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE after restart = %d %s", w.Code, w.Body)
	}
	for _, id := range ids {
		w = doReq(t, handler, http.MethodGet, responseTestPath+"/"+id, "", nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s after DELETE = %d %s", id, w.Code, w.Body)
		}
	}
}

func TestResponsesSQLiteLowFreeSpace(t *testing.T) {
	db, err := conversation.OpenSQLite(t.Context(), conversation.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "state.db"), MinFreeBytes: 1024,
		FreeBytes: func(string) (int64, error) { return 0, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("Answer without durable storage."))
	s.SetConversationStore(db)
	reply := checkResponse(t, postResponse(s, responseBody(`,"user":"visitor"`)))
	if string(reply["stored"]) != "false" || !strings.Contains(string(reply["warnings"]), `"not_stored"`) {
		t.Fatalf("low-space response = %v", reply)
	}
}
