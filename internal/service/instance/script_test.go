package instance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRunScriptPermissionsAndPayload(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method == http.MethodPost {
			if r.URL.Path != "/script/upload" {
				t.Errorf("path %s", r.URL.Path)
			}
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload["source"] != "print('hello')" || payload["filename"] != "play.py" {
				t.Errorf("payload %+v", payload)
			}
		} else if r.URL.Path != "/script/runs/0123456789abcdef" {
			t.Errorf("status path %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"status":"completed","run_id":"0123456789abcdef"}`)
	}))
	defer server.Close()
	f := newFixture(t, 4)
	f.svc.sceneURL = func(string) string { return server.URL }
	i := runningInstance(t, f, "10.142.1.23")
	ctx := context.Background()
	if _, _, err := f.svc.RunScript(ctx, i.ID, "play.py", []byte("pass"), Actor{Username: "other"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign script: %v", err)
	}
	if requests != 0 {
		t.Fatal("foreign script reached Sim")
	}
	code, _, err := f.svc.RunScript(ctx, i.ID, "play.py", []byte("\ufeffprint('hello')"), Actor{Username: "dev1"})
	if err != nil || code != 200 {
		t.Fatalf("owner %d %v", code, err)
	}
	if _, _, err := f.svc.ScriptStatus(ctx, i.ID, "0123456789abcdef", Actor{Admin: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.ScriptStatus(ctx, i.ID, "../other", Actor{Admin: true}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, _, err := f.svc.ScriptStatus(ctx, i.ID, "0123456789abcdef", Actor{Username: "other"}); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("unexpected proxy calls %d", requests)
	}
}

func TestRunScriptRequiresReadyInstance(t *testing.T) {
	f := newFixture(t, 4)
	i, err := f.svc.Create(context.Background(), createReq("pending"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	if _, _, err := f.svc.RunScript(context.Background(), i.ID, "demo.py", []byte("pass"), Actor{Username: "dev1"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("pending instance: %v", err)
	}
}
