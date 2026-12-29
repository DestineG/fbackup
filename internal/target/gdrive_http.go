package target

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
)

const (
	googleBase = "https://www.googleapis.com"
	maxRetries = 4
)

// DriveOptions uses origins without /drive/v3 or /upload/drive/v3.
type DriveOptions struct {
	APIBaseURL    string
	UploadBaseURL string
	TokenURL      string
	HTTPClient    *http.Client
	SleepFn       func(time.Duration)
}

type GoogleDriveTarget struct {
	cfg                                 config.Config
	apiBaseURL, uploadBaseURL, tokenURL string
	httpClient                          *http.Client
	sleepFn                             func(time.Duration)
	tokenMu                             sync.Mutex
	token                               string
	expires                             time.Time
}

func NewGoogleDriveTarget(c config.Config, opts DriveOptions) *GoogleDriveTarget {
	api, upload, token := opts.APIBaseURL, opts.UploadBaseURL, opts.TokenURL
	if api == "" {
		api = googleBase
	}
	if upload == "" {
		upload = api
	}
	if token == "" {
		token = c.Credentials.TokenURI
	}
	if token == "" {
		token = config.GoogleTokenURL
	}
	client := http.Client{Timeout: 2 * time.Hour}
	if opts.HTTPClient != nil {
		client = *opts.HTTPClient
	}
	// Never forward credentials or an upload body to a redirect target.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &GoogleDriveTarget{cfg: c, apiBaseURL: strings.TrimRight(api, "/"), uploadBaseURL: strings.TrimRight(upload, "/"), tokenURL: token, httpClient: &client, sleepFn: opts.SleepFn}
}

var errDrive = exitcode.New(exitcode.ExitGeneral, "Drive request failed")

// ContainsSecret is a final guard for provider-controlled output.
func (g *GoogleDriveTarget) ContainsSecret(s string) bool {
	g.tokenMu.Lock()
	defer g.tokenMu.Unlock()
	for _, v := range []string{g.cfg.Credentials.ClientSecret, g.cfg.Credentials.RefreshToken, g.token} {
		if v == "" {
			continue
		}
		encoded, _ := json.Marshal(v)
		if strings.Contains(s, v) || strings.Contains(s, string(encoded[1:len(encoded)-1])) {
			return true
		}
	}
	return false
}

// A rejected token is invalidated only if another goroutine hasn't refreshed it.
func (g *GoogleDriveTarget) access(ctx context.Context, rejected string) (string, error) {
	g.tokenMu.Lock()
	defer g.tokenMu.Unlock()
	if g.token != "" && g.token != rejected && time.Now().Add(time.Minute).Before(g.expires) {
		return g.token, nil
	}
	cred := g.cfg.Credentials
	if cred.ClientID == "" || cred.ClientSecret == "" || cred.RefreshToken == "" || !config.ValidTokenURL(g.tokenURL) {
		return "", exitcode.ErrAuth
	}
	form := url.Values{
		"grant_type": {"refresh_token"}, "client_id": {cred.ClientID}, "client_secret": {cred.ClientSecret}, "refresh_token": {cred.RefreshToken},
	}.Encode()
	req := driveRequest{method: http.MethodPost, url: g.tokenURL, tokenRequest: true, body: []byte(form), header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}}
	var data struct {
		Token   string `json:"access_token"`
		Expires int64  `json:"expires_in"`
	}
	if err := g.doJSON(ctx, req, &data); err != nil {
		return "", err
	}
	if data.Token == "" || strings.ContainsAny(data.Token, "\r\n") {
		return "", exitcode.ErrAuth
	}
	if data.Expires <= 0 {
		data.Expires = 3600
	}
	g.token = data.Token
	g.expires = time.Now().Add(time.Duration(data.Expires) * time.Second)
	return g.token, nil
}

// Only JSON and token requests use a buffered body. A resumable PUT streams
// directly from the source, starting at the offset confirmed by Drive.
type driveRequest struct {
	method, url  string
	header       http.Header
	body         []byte
	upload       *uploadSource
	tokenRequest bool
	beforeRetry  func() error
}

func jsonRequest(method, endpoint string, v any) driveRequest {
	data, _ := json.Marshal(v)
	return driveRequest{method: method, url: endpoint, header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}, body: data}
}

func (r driveRequest) make(ctx context.Context, token string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, bytes.NewReader(r.body))
	if err != nil {
		return nil, errDrive
	}
	if r.header != nil {
		req.Header = r.header.Clone()
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if r.upload != nil {
		req.ContentLength = r.upload.digest.Size - r.upload.offset
		req.GetBody = nil
		req.Body, err = r.upload.open(ctx)
		if err != nil {
			return nil, err
		}
	}
	return req, nil
}

func classify(status int, r io.Reader, isToken bool) error {
	var v struct {
		Error struct{ Errors []struct{ Reason string } }
	}
	if status == http.StatusTooManyRequests || status/100 == 5 {
		return exitcode.ErrTransient
	}
	if isToken {
		var reply struct{ Error string }
		if json.NewDecoder(io.LimitReader(r, 65536)).Decode(&reply) == nil && reply.Error == "invalid_grant" {
			return exitcode.New(exitcode.ExitAuth, "OAuth invalid_grant")
		}
		return exitcode.ErrAuth
	}
	switch status {
	case 401:
		return exitcode.ErrAuth
	case 404:
		return exitcode.ErrNotFound
	case 403:
		_ = json.NewDecoder(io.LimitReader(r, 65536)).Decode(&v)
		retry := false
		for _, item := range v.Error.Errors {
			switch item.Reason {
			case "storageQuotaExceeded":
				return exitcode.New(exitcode.ExitGeneral, "Drive storage quota exceeded")
			case "rateLimitExceeded", "userRateLimitExceeded", "backendError":
				retry = true
			}
		}
		if retry {
			return exitcode.ErrTransient
		}
	}
	return errDrive
}

func (g *GoogleDriveTarget) wait(ctx context.Context, n int) error {
	d := 250 * time.Millisecond << n
	d += rand.N(d / 4)
	if g.sleepFn != nil {
		g.sleepFn(d)
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (g *GoogleDriveTarget) do(ctx context.Context, r driveRequest) (*http.Response, error) {
	var token string
	var err error
	if !r.tokenRequest {
		if token, err = g.access(ctx, ""); err != nil {
			return nil, err
		}
	}
	refreshed := false
	for retries := 0; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := r.make(ctx, token)
		if err != nil {
			return nil, err
		}
		resp, err := g.httpClient.Do(req)
		// The transport can return before its writer goroutine finishes. Stop
		// reads before seeking again and preserve any local integrity failure.
		if body, ok := req.Body.(*uploadBody); ok {
			if readErr := body.Close(); readErr != nil {
				if resp != nil {
					resp.Body.Close()
				}
				return nil, readErr
			}
		}
		if err == nil {
			if resp.StatusCode/100 == 2 || (resp.StatusCode == statusResumeIncomplete && r.method == http.MethodPut) {
				return resp, nil
			}
			err = classify(resp.StatusCode, resp.Body, r.tokenRequest)
			resp.Body.Close()
			if resp.StatusCode == 401 && !r.tokenRequest && !refreshed {
				refreshed = true
				if token, err = g.access(ctx, token); err != nil {
					return nil, err
				}
				continue
			}
		} else {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			err = exitcode.ErrTransient
		}
		// A failed PUT may already have committed some or all of its body.
		// Only upload can decide what to send after probing the session.
		if r.method == http.MethodPut || err != exitcode.ErrTransient || retries >= maxRetries {
			return nil, err
		}
		if err = g.wait(ctx, retries); err != nil {
			return nil, err
		}
		if r.beforeRetry != nil {
			if err = r.beforeRetry(); err != nil {
				return nil, err
			}
		}
		retries++
	}
}

func (g *GoogleDriveTarget) doJSON(ctx context.Context, r driveRequest, out any) error {
	resp, err := g.do(ctx, r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out) != nil {
		return errDrive
	}
	return nil
}
