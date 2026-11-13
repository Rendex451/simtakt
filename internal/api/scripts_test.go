package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aura-mngr/internal/service/instance"
)

func scriptMultipart(t *testing.T, names []string, source []byte) (*bytes.Buffer, string) {
	t.Helper()
	body := new(bytes.Buffer)
	writer := multipart.NewWriter(body)
	for _, name := range names {
		part, err := writer.CreateFormFile("script", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(source); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return body, writer.FormDataContentType()
}

func TestUploadInstanceScript(t *testing.T) {
	s := newInstancesServer(t)
	body, contentType := scriptMultipart(t, []string{"cartpole_playback.py"}, []byte("print('hello')"))
	req := httptest.NewRequest(http.MethodPost, "/instances/a1b2c3d4/script/upload", body)
	req.Header.Set("Authorization", "Bearer "+s.dev)
	req.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	s.h.ServeHTTP(w, req)
	if w.Code != 200 || s.fake.proxyPath != "cartpole_playback.py" || s.fake.proxyBody != "print('hello')" || s.fake.actor.Username != "dev1" {
		t.Fatalf("upload %d %s %+v", w.Code, w.Body.String(), s.fake)
	}
	code, _ := s.do(t, "GET", "/instances/a1b2c3d4/script/runs/0123456789abcdef", s.dev, "")
	if code != 200 || s.fake.proxyPath != "0123456789abcdef" {
		t.Fatal("status request not forwarded")
	}
	s.fake.mutateErr = instance.ErrForbidden
	body, contentType = scriptMultipart(t, []string{"test.py"}, []byte("pass"))
	req = httptest.NewRequest("POST", "/instances/a1b2c3d4/script/upload", body)
	req.Header.Set("Authorization", "Bearer "+s.dev)
	req.Header.Set("Content-Type", contentType)
	w = httptest.NewRecorder()
	s.h.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
}

func TestUploadInstanceScriptValidationAndRole(t *testing.T) {
	s := newInstancesServer(t)
	for _, tc := range []struct {
		name   string
		names  []string
		source []byte
		token  string
		want   int
	}{
		{"empty", []string{"test.py"}, nil, s.dev, 400},
		{"type", []string{"test.txt"}, []byte("pass"), s.dev, 400},
		{"path", []string{"../test.py"}, []byte("pass"), s.dev, 400},
		{"utf8", []string{"test.py"}, []byte{0xff}, s.dev, 400},
		{"multiple", []string{"first.py", "second.py"}, []byte("pass"), s.dev, 400},
		{"large", []string{"test.py"}, bytes.Repeat([]byte("x"), instance.MaxScriptSize+1), s.dev, 413},
		{"unauthorized", []string{"test.py"}, []byte("pass"), "", 401},
		{"prod role", []string{"test.py"}, []byte("pass"), s.devProd, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, contentType := scriptMultipart(t, tc.names, tc.source)
			req := httptest.NewRequest("POST", "/instances/a1b2c3d4/script/upload", body)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			req.Header.Set("Content-Type", contentType)
			w := httptest.NewRecorder()
			s.h.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	if code, _ := s.do(t, "POST", "/instances/a1b2c3d4/script/upload", s.dev, strings.Repeat("x", 10)); code != 400 {
		t.Fatal(code)
	}
}
