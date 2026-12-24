package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) (*httptest.Server, *Store, string) {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := store.AddFamily("Mahood")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store, maxUpload: 1 << 20, quota: 4 << 20, heartbeat: time.Second, version: "test"}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, store, token
}

func do(t *testing.T, method, url, token string, body []byte) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestUploadListDownload(t *testing.T) {
	ts, _, token := newTestServer(t)
	var metas []FileMeta
	for i, body := range []string{"one", "two", "three"} {
		res := do(t, "POST", ts.URL+"/v1/files?name=ops-dev-"+string(rune('a'+i))+".bin", token, []byte(body))
		if res.StatusCode != 201 {
			t.Fatalf("upload status %d", res.StatusCode)
		}
		var m FileMeta
		json.NewDecoder(res.Body).Decode(&m)
		res.Body.Close()
		metas = append(metas, m)
	}
	if metas[2].Seq != 3 {
		t.Fatalf("seq = %d", metas[2].Seq)
	}
	res := do(t, "GET", ts.URL+"/v1/files?after=1", token, nil)
	var list struct {
		Files  []FileMeta
		Latest int64
	}
	json.NewDecoder(res.Body).Decode(&list)
	if len(list.Files) != 2 || list.Latest != 3 || list.Files[0].Name != "ops-dev-b.bin" {
		t.Fatalf("list = %+v", list)
	}
	res = do(t, "GET", ts.URL+"/v1/files/"+metas[1].ID, token, nil)
	b, _ := io.ReadAll(res.Body)
	if string(b) != "two" {
		t.Fatalf("download = %q", b)
	}
}

func TestAuth(t *testing.T) {
	ts, store, token := newTestServer(t)
	for _, tok := range []string{"", "nope", token + "x"} {
		if res := do(t, "GET", ts.URL+"/v1/family", tok, nil); res.StatusCode != 401 {
			t.Fatalf("token %q: status %d", tok, res.StatusCode)
		}
	}
	// A second family can't see the first family's files.
	do(t, "POST", ts.URL+"/v1/files?name=ops-a.bin", token, []byte("secret")).Body.Close()
	_, other, _ := store.AddFamily("Grandparents")
	res := do(t, "GET", ts.URL+"/v1/files", other, nil)
	var list struct{ Files []FileMeta }
	json.NewDecoder(res.Body).Decode(&list)
	if len(list.Files) != 0 {
		t.Fatalf("other family sees %d files", len(list.Files))
	}
	// Reset token: old stops working.
	newTok, _ := store.ResetToken("Mahood")
	time.Sleep(10 * time.Millisecond)
	if res := do(t, "GET", ts.URL+"/v1/family", token, nil); res.StatusCode != 401 {
		t.Fatalf("old token still works")
	}
	if res := do(t, "GET", ts.URL+"/v1/family", newTok, nil); res.StatusCode != 200 {
		t.Fatalf("new token refused")
	}
}

func TestLimits(t *testing.T) {
	ts, _, token := newTestServer(t)
	for _, name := range []string{"", "../x", ".hidden", "a/b", strings.Repeat("a", 201)} {
		if res := do(t, "POST", ts.URL+"/v1/files?name="+name, token, []byte("x")); res.StatusCode != 400 {
			t.Fatalf("name %q: status %d", name, res.StatusCode)
		}
	}
	big := make([]byte, 1<<20+1)
	if res := do(t, "POST", ts.URL+"/v1/files?name=big", token, big); res.StatusCode != 413 {
		t.Fatalf("big upload: status %d", res.StatusCode)
	}
	mb := make([]byte, 1<<20)
	for i := 0; i < 4; i++ {
		if res := do(t, "POST", ts.URL+"/v1/files?name=f", token, mb); res.StatusCode != 201 {
			t.Fatalf("upload %d: status %d", i, res.StatusCode)
		}
	}
	if res := do(t, "POST", ts.URL+"/v1/files?name=f", token, []byte("x")); res.StatusCode != 507 {
		t.Fatalf("over quota: status %d", res.StatusCode)
	}
}

func TestEventsReplayAndLive(t *testing.T) {
	ts, _, token := newTestServer(t)
	do(t, "POST", ts.URL+"/v1/files?name=ops-1.bin", token, []byte("1")).Body.Close()
	do(t, "POST", ts.URL+"/v1/files?name=ops-2.bin", token, []byte("2")).Body.Close()

	req, _ := http.NewRequest("GET", ts.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Last-Event-ID", "1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got := make(chan string, 10)
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			if l := sc.Text(); strings.HasPrefix(l, "data: ") {
				var m FileMeta
				json.Unmarshal([]byte(l[6:]), &m)
				got <- m.Name
			}
		}
	}()
	expect := func(name string) {
		select {
		case n := <-got:
			if n != name {
				t.Fatalf("got %s, want %s", n, name)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s", name)
		}
	}
	expect("ops-2.bin") // replayed from Last-Event-ID
	do(t, "POST", ts.URL+"/v1/files?name=ops-3.bin", token, []byte("3")).Body.Close()
	expect("ops-3.bin") // live
}

func TestPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	s1, _ := OpenStore(dir)
	f, _, _ := s1.AddFamily("Mahood")
	s1.Put(f.ID, "ops-a.bin", strings.NewReader("hello"), 100, 0)
	s1.Put(f.ID, "ops-b.bin", strings.NewReader("world"), 100, 0)

	s2, _ := OpenStore(dir)
	files, latest, _ := s2.List(f.ID, 0, 0)
	if len(files) != 2 || latest != 2 {
		t.Fatalf("after restart: %d files, latest %d", len(files), latest)
	}
	m, _ := s2.Put(f.ID, "ops-c.bin", strings.NewReader("!"), 100, 0)
	if m.Seq != 3 {
		t.Fatalf("seq after restart = %d", m.Seq)
	}
}

func TestCheckCommand(t *testing.T) {
	ts, _, token := newTestServer(t)
	if err := check([]string{ts.URL, token}); err != nil {
		t.Fatal(err)
	}
	if err := check([]string{ts.URL, "wrong"}); err == nil {
		t.Fatal("check passed with a wrong token")
	}
}
