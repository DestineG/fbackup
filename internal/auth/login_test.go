package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
)

type noticeWriter chan string

func (ch noticeWriter) Write(p []byte) (int, error) {
	ch <- string(p)
	return len(p), nil
}

func TestLoginPKCE(t *testing.T) {
	for _, mode := range []string{"success", "denied", "no refresh"} {
		t.Run(mode, func(t *testing.T) {
			challenge := make(chan string, 1)
			token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "denied" {
					t.Error("denied authorization exchanged")
					w.WriteHeader(400)
					return
				}
				if r.Method != "POST" || r.FormValue("grant_type") != "authorization_code" || r.FormValue("client_id") != "desktop" || r.FormValue("client_secret") != "secret-test" || r.FormValue("code") != "local-code" || !strings.HasPrefix(r.FormValue("redirect_uri"), "http://127.0.0.1:") {
					t.Error("invalid code exchange")
				}
				verifier := r.FormValue("code_verifier")
				hash := sha256.Sum256([]byte(verifier))
				if len(verifier) < 43 || base64.RawURLEncoding.EncodeToString(hash[:]) != <-challenge {
					t.Error("invalid verifier")
				}
				if mode == "no refresh" {
					fmt.Fprint(w, `{"access_token":"access-test"}`)
					return
				}
				fmt.Fprint(w, `{"refresh_token":"refresh-test","access_token":"access-test"}`)
			}))
			defer token.Close()
			dir := t.TempDir()
			client, out := filepath.Join(dir, "client.json"), filepath.Join(dir, "nested", "out.json")
			data := fmt.Sprintf(`{"installed":{"client_id":"desktop","client_secret":"secret-test","token_uri":%q}}`, token.URL)
			if err := os.WriteFile(client, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			link := make(noticeWriter, 1)
			done := make(chan error, 1)
			go func() { done <- Login(ctx, client, out, link) }()
			var line string
			select {
			case line = <-link:
			case err := <-done:
				t.Fatal("login failed early", err)
			case <-ctx.Done():
				t.Fatal("listener timeout")
			}
			if strings.Contains(line, "secret-test") || strings.Contains(line, "desktop") {
				t.Fatal("client data in notice")
			}
			// Never follow the redirect to Google. Simulate only the local callback.
			browser := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			visit := func(address string, want int) *url.URL {
				t.Helper()
				if !strings.HasPrefix(address, "http://127.0.0.1:") {
					t.Fatal("expected loopback")
				}
				resp, err := browser.Get(address)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != want || bytes.Contains(b, []byte("local-code")) {
					t.Fatal("callback status or disclosure", resp.StatusCode)
				}
				u, _ := resp.Location()
				return u
			}
			fields := strings.Fields(line)
			auth := visit(fields[len(fields)-1], 302)
			if auth == nil || auth.Hostname() != "accounts.google.com" {
				t.Fatal("authorization redirect")
			}
			q := auth.Query()
			if q.Get("scope") != scope || q.Get("code_challenge_method") != "S256" || q.Get("access_type") != "offline" || q.Get("state") == "" || q.Get("client_secret") != "" {
				t.Fatal("unsafe authorization parameters")
			}
			challenge <- q.Get("code_challenge")
			uri := q.Get("redirect_uri")
			visit(uri+"?state=wrong&code=local-code", 400)
			values := url.Values{"state": {q.Get("state")}, "code": {"local-code"}}
			if mode == "denied" {
				values.Set("error", "access_denied")
			}
			visit(uri+"?"+values.Encode(), 200)
			err := <-done
			if mode != "success" {
				if exitcode.Code(err) != 2 {
					t.Fatal("expected auth error", err)
				}
				if _, err = os.Stat(out); !os.IsNotExist(err) {
					t.Fatal("failed login wrote credentials")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(out)
			var c config.Credentials
			if err != nil || json.Unmarshal(b, &c) != nil || c.RefreshToken != "refresh-test" || c.ClientSecret != "secret-test" || c.ClientID != "desktop" || bytes.Contains(b, []byte("access-test")) {
				t.Fatal("wrong credentials saved")
			}
			fi, err := os.Stat(out)
			if err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
				t.Fatal("unsafe permissions")
			}
		})
	}
}

func TestLoginInvalid(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c")
	for _, data := range []string{"{", `{"installed":{"client_id":"id","client_secret":"private","token_uri":"https://untrusted.invalid/"}}`} {
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Login(t.Context(), p, p, io.Discard); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("invalid client handling")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := authorize(ctx, "public", "unused", io.Discard)
	if exitcode.Code(err) != 2 {
		t.Fatal("cancellation", err)
	}
}
