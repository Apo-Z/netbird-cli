package client

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// Public OAuth client of NetBird's embedded IdP.
	DefaultOAuthClientID = "netbird-cli"
	DefaultOAuthScopes   = "openid profile email groups offline_access"

	// The only loopback redirect the embedded IdP reliably accepts: http://localhost:53000/
	oauthRedirectPort = "53000"

	deviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"
)

var oauthHTTP = &http.Client{Timeout: 30 * time.Second}

// OAuthSettings identifies the OAuth client to log in with.
type OAuthSettings struct {
	Issuer     string `json:"issuer"`
	ClientID   string `json:"client_id"`
	Audience   string `json:"audience,omitempty"`
	Scopes     string `json:"scopes"`
	UseIDToken bool   `json:"use_id_token,omitempty"`
}

// OAuthSession is a logged-in session, as stored in the credentials file.
type OAuthSession struct {
	OAuthSettings
	TokenEndpoint string    `json:"token_endpoint"`
	Token         string    `json:"token"` // sent to the API: access token, or ID token with UseIDToken
	RefreshToken  string    `json:"refresh_token,omitempty"`
	Expiry        time.Time `json:"expiry,omitzero"`
}

// Expired reports whether the token is expired or about to be.
func (s *OAuthSession) Expired() bool {
	return !s.Expiry.IsZero() && time.Now().Add(30*time.Second).After(s.Expiry)
}

// OIDCProvider is the part of the OIDC discovery document the login flows use.
type OIDCProvider struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	DeviceEndpoint        string `json:"device_authorization_endpoint"`
}

type DeviceAuth struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

type oauthTokens struct {
	AccessToken  string `json:"access_token"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// OAuthError is an error response of the identity provider (RFC 6749 §5.2).
type OAuthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e *OAuthError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Description)
	}
	return e.Code
}

// DiscoverOIDC fetches the provider's discovery document.
func DiscoverOIDC(ctx context.Context, issuer string) (*OIDCProvider, error) {
	issuer = strings.TrimRight(issuer, "/")
	req, err := http.NewRequestWithContext(ctx, "GET", issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	var p OIDCProvider
	if err := doOAuth(req, &p); err != nil {
		return nil, fmt.Errorf("OIDC discovery on %s: %w", issuer, err)
	}
	if strings.TrimRight(p.Issuer, "/") != issuer {
		return nil, fmt.Errorf("OIDC discovery on %s: provider announces another issuer %q", issuer, p.Issuer)
	}
	if p.TokenEndpoint == "" {
		return nil, fmt.Errorf("OIDC discovery on %s: no token endpoint", issuer)
	}
	return &p, nil
}

// LoginBrowser runs the authorization code flow with PKCE. show receives the URL to open.
func (p *OIDCProvider) LoginBrowser(ctx context.Context, s OAuthSettings, show func(authURL string)) (*OAuthSession, error) {
	if p.AuthorizationEndpoint == "" {
		return nil, errors.New("the identity provider has no authorization endpoint")
	}
	authURL, err := url.Parse(p.AuthorizationEndpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid authorization endpoint: %w", err)
	}
	listeners, err := listenLoopback()
	if err != nil {
		return nil, err
	}

	state, verifier := rand.Text(), rand.Text()+rand.Text()
	challenge := sha256.Sum256([]byte(verifier))
	redirectURI := "http://localhost:" + oauthRedirectPort + "/"

	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", s.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", s.Scopes)
	q.Set("state", state)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	q.Set("code_challenge_method", "S256")
	if s.Audience != "" {
		q.Set("audience", s.Audience)
	}
	authURL.RawQuery = q.Encode()

	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			// Anything without our state is not the provider's answer: keep waiting.
			if r.URL.Path != "/" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) == 0 {
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			res := result{code: q.Get("code")}
			msg := "Login received. You can close this tab and go back to the terminal."
			if e := q.Get("error"); e != "" {
				res.err = &OAuthError{Code: e, Description: q.Get("error_description")}
			} else if res.code == "" {
				res.err = errors.New("the identity provider returned no authorization code")
			}
			if res.err != nil {
				msg = "Login failed. See the terminal for details."
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprintln(w, msg)
			select {
			case done <- res:
			default:
			}
		}),
	}
	for _, l := range listeners {
		go srv.Serve(l)
	}
	defer func() {
		// Graceful, so the browser gets its answer.
		stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(stop)
	}()

	show(authURL.String())

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-done:
		if res.err != nil {
			return nil, res.err
		}
		return requestSession(ctx, OAuthSession{OAuthSettings: s, TokenEndpoint: p.TokenEndpoint}, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {res.code},
			"redirect_uri":  {redirectURI},
			"code_verifier": {verifier},
		})
	}
}

// listenLoopback listens on the redirect port, on IPv4 and, when available, IPv6 ("localhost"
// may resolve to either in the browser).
func listenLoopback() ([]net.Listener, error) {
	l4, err := net.Listen("tcp", "127.0.0.1:"+oauthRedirectPort)
	if err != nil {
		return nil, fmt.Errorf("cannot listen for the browser's answer, free the port or use --device: %w", err)
	}
	listeners := []net.Listener{l4}
	if l6, err := net.Listen("tcp", "[::1]:"+oauthRedirectPort); err == nil {
		listeners = append(listeners, l6)
	}
	return listeners, nil
}

// LoginDevice runs the device code flow. show receives the code and URL to give the user.
func (p *OIDCProvider) LoginDevice(ctx context.Context, s OAuthSettings, show func(*DeviceAuth)) (*OAuthSession, error) {
	if p.DeviceEndpoint == "" {
		return nil, errors.New("the identity provider does not support the device code flow")
	}
	form := url.Values{"client_id": {s.ClientID}, "scope": {s.Scopes}}
	if s.Audience != "" {
		form.Set("audience", s.Audience)
	}
	var auth DeviceAuth
	if err := postForm(ctx, p.DeviceEndpoint, form, &auth); err != nil {
		return nil, err
	}
	show(&auth)

	if auth.ExpiresIn > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(auth.ExpiresIn)*time.Second)
		defer cancel()
	}
	interval := time.Duration(auth.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		session, err := requestSession(ctx, OAuthSession{OAuthSettings: s, TokenEndpoint: p.TokenEndpoint}, url.Values{
			"grant_type":  {deviceGrantType},
			"device_code": {auth.DeviceCode},
		})
		var oauthErr *OAuthError
		if errors.As(err, &oauthErr) {
			switch oauthErr.Code {
			case "authorization_pending":
				continue
			case "slow_down":
				interval += 5 * time.Second
				continue
			}
		}
		return session, err
	}
}

// Refresh returns a new session obtained with the refresh token.
func (s *OAuthSession) Refresh(ctx context.Context) (*OAuthSession, error) {
	if s.RefreshToken == "" {
		return nil, errors.New("the session has no refresh token")
	}
	return requestSession(ctx, *s, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {s.RefreshToken},
	})
}

// requestSession calls the token endpoint and returns base updated with the new tokens.
func requestSession(ctx context.Context, base OAuthSession, form url.Values) (*OAuthSession, error) {
	form.Set("client_id", base.ClientID)
	var t oauthTokens
	if err := postForm(ctx, base.TokenEndpoint, form, &t); err != nil {
		return nil, err
	}
	base.Token = t.AccessToken
	if base.UseIDToken {
		base.Token = t.IDToken
	}
	if base.Token == "" {
		return nil, errors.New("the identity provider returned no usable token")
	}
	// Providers that do not rotate refresh tokens leave it out of the response.
	if t.RefreshToken != "" {
		base.RefreshToken = t.RefreshToken
	}
	base.Expiry = jwtExpiry(base.Token)
	if base.Expiry.IsZero() && t.ExpiresIn > 0 {
		base.Expiry = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	}
	return &base, nil
}

// jwtExpiry reads the exp claim, zero if there is none. The API server verifies the token.
func jwtExpiry(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if json.Unmarshal(data, &claims) != nil || claims.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(int64(claims.Exp), 0)
}

func postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return doOAuth(req, out)
}

func doOAuth(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := oauthHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var oauthErr OAuthError
		if json.Unmarshal(data, &oauthErr) == nil && oauthErr.Code != "" {
			return &oauthErr
		}
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, req.URL.Host)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("invalid JSON response from %s", req.URL.Host)
	}
	return nil
}
