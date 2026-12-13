package docker

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDaemon serves h on a unix socket and returns a client for it. The socket
// lives in a short temp path: macOS limits unix socket paths to 104 bytes, which
// t.TempDir() can exceed for long test names.
func fakeDaemon(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return New(sock)
}

func TestCreateSendsExactlyTheContract(t *testing.T) {
	var gotPath, gotName string
	var body map[string]json.RawMessage
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotName = r.URL.Path, r.URL.Query().Get("name")
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("body is not JSON: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"abc123","Warnings":[]}`))
	})
	id, err := c.Create(context.Background(), CreateRequest{
		Name:  "ci-akd-1-abcdef",
		Image: "runner:1",
		User:  "1001",
		Env:   []string{"A=b"},
		HostConfig: HostConfig{
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges"},
			AutoRemove:  true,
			NetworkMode: "runner-agent",
		},
	})
	if err != nil || id != "abc123" {
		t.Fatalf("Create = %q, %v", id, err)
	}
	if gotPath != "/"+APIVersion+"/containers/create" || gotName != "ci-akd-1-abcdef" {
		t.Errorf("path=%q name=%q", gotPath, gotName)
	}
	var hc map[string]json.RawMessage
	if err := json.Unmarshal(body["HostConfig"], &hc); err != nil {
		t.Fatal(err)
	}
	if string(hc["CapDrop"]) != `["ALL"]` || string(hc["AutoRemove"]) != `true` {
		t.Errorf("HostConfig = %s", body["HostConfig"])
	}
	if _, set := hc["Privileged"]; set {
		t.Errorf("Privileged must not be sent unless set: %s", body["HostConfig"])
	}
	if _, set := body["Name"]; set {
		t.Errorf("Name belongs in the query, not the body: %s", body["Name"])
	}
}

func TestCreateSendsPrivilegedOnlyWhenSet(t *testing.T) {
	var raw []byte
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"x1"}`))
	})
	if _, err := c.Create(context.Background(), CreateRequest{Name: "n1", Image: "i", HostConfig: HostConfig{Privileged: true}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"Privileged":true`) {
		t.Errorf("Privileged:true missing from %s", raw)
	}
}

func TestCreateRejectsUnsafeNames(t *testing.T) {
	called := false
	c := fakeDaemon(t, func(http.ResponseWriter, *http.Request) { called = true })
	for _, name := range []string{"", "a b", "../x", "a/b", "-lead", "a?force=1"} {
		if _, err := c.Create(context.Background(), CreateRequest{Name: name, Image: "i"}); err == nil {
			t.Errorf("Create accepted name %q", name)
		}
	}
	if called {
		t.Error("an invalid name reached the daemon")
	}
}

func TestListFiltersByLabelAndIncludesStopped(t *testing.T) {
	var q map[string][]string
	var gotAll string
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		gotAll = r.URL.Query().Get("all")
		if r.URL.Path != "/"+APIVersion+"/containers/json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &q); err != nil {
			t.Errorf("filters is not JSON: %v", err)
		}
		_, _ = w.Write([]byte(`[{"Id":"id1","Names":["/ci-akd-1-abcdef"],"Created":1700000000,"State":"exited","Labels":{"bcx-tier":"akd"}}]`))
	})
	got, err := c.List(context.Background(), "bcx-managed=ci", "bcx-tenant=ekd-akd")
	if err != nil {
		t.Fatal(err)
	}
	if gotAll != "1" {
		t.Errorf("all = %q, want 1 (stopped containers count)", gotAll)
	}
	if len(q["label"]) != 2 || q["label"][0] != "bcx-managed=ci" || q["label"][1] != "bcx-tenant=ekd-akd" {
		t.Errorf("filters = %v", q)
	}
	if len(got) != 1 || got[0].ID != "id1" || got[0].Name != "ci-akd-1-abcdef" || got[0].State != "exited" ||
		got[0].Created.Unix() != 1700000000 || got[0].Labels["bcx-tier"] != "akd" {
		t.Errorf("List = %+v", got)
	}
}

func TestListWithoutSelectorIsRefused(t *testing.T) {
	c := fakeDaemon(t, func(http.ResponseWriter, *http.Request) { t.Error("daemon must not be asked") })
	if _, err := c.List(context.Background()); err == nil {
		t.Error("an unscoped list would enumerate every container on the box")
	}
}

func TestRemoveUnknownIsNil(t *testing.T) {
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container: gone1"}`))
	})
	if err := c.Remove(context.Background(), "gone1", true); err != nil {
		t.Errorf("404 must be nil (idempotent), got %v", err)
	}
}

func TestRemoveNeverTouchesOtherThanGivenID(t *testing.T) {
	var paths []string
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.RequestURI())
		w.WriteHeader(http.StatusNoContent)
	})
	if err := c.Remove(context.Background(), "abc123", true); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != "DELETE /"+APIVersion+"/containers/abc123?force=1&v=1" {
		t.Errorf("requests = %v", paths)
	}
	for _, bad := range []string{"", "../images/x", "a/b", "abc?x=1", "abc 1"} {
		if err := c.Remove(context.Background(), bad, true); err == nil {
			t.Errorf("Remove accepted id %q", bad)
		}
	}
	if len(paths) != 1 {
		t.Errorf("an invalid id reached the daemon: %v", paths)
	}
}

func TestStartTreatsNotModifiedAsStarted(t *testing.T) {
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+APIVersion+"/containers/abc123/start" || r.Method != http.MethodPost {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusNotModified)
	})
	if err := c.Start(context.Background(), "abc123"); err != nil {
		t.Errorf("304 = already started, got %v", err)
	}
}

func TestErrorsDoNotLeakEnvValues(t *testing.T) {
	secret := strings.Repeat("x", 400) + "SECRETTAIL"
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"bad config Env=[ACTIONS_RUNNER_INPUT_JITCONFIG=` + secret + `]"}`))
	})
	_, err := c.Create(context.Background(), CreateRequest{Name: "n1", Image: "i"})
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "SECRETTAIL") {
		t.Errorf("error carries the untruncated body: %v", err)
	}
	ae, ok := err.(*APIError)
	if !ok || ae.Status != http.StatusInternalServerError {
		t.Fatalf("err = %#v", err)
	}
	if len(ae.Message) > 200 {
		t.Errorf("message not truncated: %d bytes", len(ae.Message))
	}
}

func TestAPIErrorQuotesMessage(t *testing.T) {
	e := &APIError{Status: 500, Message: "a\nb"}
	if strings.Contains(e.Error(), "\n") {
		t.Errorf("newline forged into log line: %q", e.Error())
	}
}

func TestPingOK(t *testing.T) {
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_ping" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte("OK"))
	})
	if err := c.Ping(context.Background()); err != nil {
		t.Error(err)
	}
}

func TestPingFailsWhenSocketMissing(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "none.sock"))
	if err := c.Ping(context.Background()); err == nil {
		t.Error("want error for a missing socket")
	}
}

func TestPingFailsOnUnexpectedBody(t *testing.T) {
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("hello")) })
	if err := c.Ping(context.Background()); err == nil {
		t.Error("a non-docker answer must not pass for a daemon")
	}
}

func TestNewDefaultSocket(t *testing.T) {
	if New("").socketPath != DefaultSocket {
		t.Errorf("default socket = %q", New("").socketPath)
	}
}

func frame(stream byte, text string) []byte {
	n := len(text)
	return append([]byte{stream, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}, text...)
}

func TestWaitReturnsTheExitCode(t *testing.T) {
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/"+APIVersion+"/containers/abc123/wait" || r.URL.Query().Get("condition") != "not-running" {
			t.Errorf("%s %s", r.Method, r.URL.RequestURI())
		}
		_, _ = w.Write([]byte(`{"StatusCode":3}`))
	})
	code, err := c.Wait(context.Background(), "abc123")
	if err != nil || code != 3 {
		t.Errorf("got (%d, %v)", code, err)
	}
}

func TestWaitWithoutStatusCodeIsAnError(t *testing.T) {
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	if _, err := c.Wait(context.Background(), "abc123"); err == nil {
		t.Error("an exit code of 0 must not be invented from an empty reply")
	}
}

func TestLogsDemuxesBothStreamsInOrder(t *testing.T) {
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stdout") != "1" || r.URL.Query().Get("stderr") != "1" {
			t.Errorf("query = %v", r.URL.Query())
		}
		_, _ = w.Write(append(frame(1, "out1\n"), frame(2, "err1\n")...))
	})
	got, err := c.Logs(context.Background(), "abc123")
	if err != nil || string(got) != "out1\nerr1\n" {
		t.Errorf("got (%q, %v)", got, err)
	}
}

func TestDemuxRejectsMalformedStreams(t *testing.T) {
	for name, raw := range map[string][]byte{
		"plain text": []byte("hello world, not framed"),
		"truncated":  frame(1, "abcdef")[:10],
		"short":      {1, 0, 0},
	} {
		if _, err := demuxLogs(raw); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if out, err := demuxLogs(nil); err != nil || len(out) != 0 {
		t.Errorf("empty stream: (%q, %v)", out, err)
	}
}
