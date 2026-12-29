// Package auth implements the installed-application OAuth flow with PKCE.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/target"
)

const (
	authURL = "https://accounts.google.com/o/oauth2/v2/auth"
	scope   = "https://www.googleapis.com/auth/drive.file"
)

func nonce() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// The terminal only displays a loopback link. The verifier stays in memory.
func authorize(ctx context.Context, clientID, verifier string, notice io.Writer) (string, string, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", "", exitcode.New(exitcode.ExitGeneral, "cannot open login listener")
	}
	defer listener.Close()
	host := listener.Addr().String()
	local := "http://" + host
	redirect := local + "/callback"
	state := nonce()
	sum := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"client_id": {clientID}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {scope},
		"access_type": {"offline"}, "prompt": {"consent"}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}
	codes := make(chan string, 1)
	start := "/start/" + nonce()
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		ErrorLog: log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			if r.Host != host || r.Method != http.MethodGet {
				w.WriteHeader(400)
				return
			}
			switch r.URL.Path {
			case start:
				w.Header().Set("Location", authURL+"?"+params.Encode())
				w.WriteHeader(http.StatusFound)
			case "/callback":
				q := r.URL.Query()
				if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
					w.WriteHeader(400)
					return
				}
				code := q.Get("code")
				if q.Get("error") != "" {
					code = ""
				}
				select {
				case codes <- code:
					fmt.Fprintln(w, "Return to fbackup to check the result.")
				default:
					w.WriteHeader(409)
				}
			default:
				w.WriteHeader(404)
			}
		}),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	defer server.Close()
	if _, err = fmt.Fprintln(notice, "Open in your browser:", local+start); err != nil {
		return "", "", err
	}
	select {
	case <-ctx.Done():
		return "", "", exitcode.New(exitcode.ExitAuth, "login canceled or timed out")
	case <-stopped:
		return "", "", exitcode.ErrAuth
	case code := <-codes:
		_ = server.Shutdown(ctx)
		if code == "" {
			return "", "", exitcode.ErrAuth
		}
		return code, redirect, nil
	}
}

func Login(ctx context.Context, clientFile, out string, notice io.Writer) error {
	data, err := os.ReadFile(clientFile)
	var client struct {
		Installed config.Credentials `json:"installed"`
	}
	if err != nil || json.Unmarshal(data, &client) != nil {
		return exitcode.New(exitcode.ExitGeneral, "cannot read desktop OAuth configuration")
	}
	c := client.Installed
	if c.TokenURI == "" {
		c.TokenURI = config.GoogleTokenURL
	}
	if c.ClientID == "" || c.ClientSecret == "" || !config.ValidTokenURL(c.TokenURI) {
		return exitcode.New(exitcode.ExitGeneral, "invalid desktop OAuth configuration")
	}
	if !config.ValidOutputFile(out) {
		return config.ErrPath
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	verifier := nonce()
	code, redirect, err := authorize(ctx, c.ClientID, verifier, notice)
	if err != nil {
		return err
	}
	values := url.Values{
		"client_id": {c.ClientID}, "client_secret": {c.ClientSecret}, "redirect_uri": {redirect},
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
	}
	httpClient := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURI, strings.NewReader(values.Encode()))
	if err != nil {
		return exitcode.ErrAuth
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpClient.Do(req)
	if err != nil {
		return exitcode.ErrAuth
	}
	defer resp.Body.Close()
	var token struct {
		Refresh string `json:"refresh_token"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&token) != nil || token.Refresh == "" {
		return exitcode.ErrAuth
	}
	c.RefreshToken = token.Refresh
	dir := filepath.Dir(out)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return target.AtomicWrite(root, filepath.Base(out), func(w io.Writer) error { return json.NewEncoder(w).Encode(c) })
}
