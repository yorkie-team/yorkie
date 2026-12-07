/*
 * Copyright 2026 The Yorkie Authors. All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/cmap"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/backend/database/memory"
)

// newGitHubStub serves the token and user endpoints of a GitHub OAuth app.
// The user endpoint answers with the given login. tokenRequests counts the
// code exchanges.
func newGitHubStub(t *testing.T, login string, tokenRequests *atomic.Int32) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		tokenRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token": "github-access-token",
			"token_type":   "bearer",
		})
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"login": login})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// signInWithGitHub runs the login and callback steps of the GitHub flow
// against the handler and returns the callback response.
func signInWithGitHub(t *testing.T, handler http.Handler) *http.Response {
	login := httptest.NewRecorder()
	handler.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/github/login", nil))
	require.Equal(t, http.StatusTemporaryRedirect, login.Code)

	location, err := url.Parse(login.Header().Get("Location"))
	require.NoError(t, err)
	state := location.Query().Get("state")
	require.NotEmpty(t, state)

	callback := httptest.NewRecorder()
	handler.ServeHTTP(callback, withStateCookie(httptest.NewRequest(
		http.MethodGet,
		"/auth/github/callback?code=code&state="+url.QueryEscape(state),
		nil,
	), state))
	return callback.Result()
}

// withStateCookie adds the state cookie the browser got at login to the
// request.
func withStateCookie(r *http.Request, state string) *http.Request {
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: state})
	return r
}

// newGitHubAuthHandler returns an auth handler on a memory backend whose
// GitHub endpoints answer with the given login.
func newGitHubAuthHandler(t *testing.T, login string) (http.Handler, *backend.Backend) {
	handler, be, _ := newCountingGitHubAuthHandler(t, login)
	return handler, be
}

// newCountingGitHubAuthHandler is newGitHubAuthHandler that also returns the
// number of code exchanges the GitHub stub served.
func newCountingGitHubAuthHandler(t *testing.T, login string) (http.Handler, *backend.Backend, *atomic.Int32) {
	db, err := memory.New()
	require.NoError(t, err)
	be := &backend.Backend{DB: db}

	tokenRequests := &atomic.Int32{}
	github := newGitHubStub(t, login, tokenRequests)
	_, handler, err := NewAuthHandler(be, NewTokenManager("test-secret-key", time.Hour), Config{
		GitHubClientID:            "client-id",
		GitHubClientSecret:        "client-secret",
		GitHubRedirectURL:         "http://localhost/auth/github/callback",
		GitHubCallbackRedirectURL: "http://localhost/dashboard",
		GitHubAuthURL:             github.URL + "/authorize",
		GitHubTokenURL:            github.URL + "/token",
		GitHubUserURL:             github.URL + "/user",
	})
	require.NoError(t, err)
	return handler, be, tokenRequests
}

func TestGitHubCallback(t *testing.T) {
	t.Run("signs in a new GitHub user", func(t *testing.T) {
		handler, _ := newGitHubAuthHandler(t, "octocat")

		resp := signInWithGitHub(t, handler)
		requireSignedIn(t, resp)

		var session *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == types.SessionKey {
				session = c
			}
		}
		require.NotNil(t, session)
		assert.NotEmpty(t, session.Value)

		again := signInWithGitHub(t, handler)
		requireSignedIn(t, again, "a returning GitHub user was refused")
		assert.Equal(t, "http://localhost/dashboard", again.Header.Get("Location"))
	})

	t.Run("sends the browser back to the dashboard when GitHub fails", func(t *testing.T) {
		github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		t.Cleanup(github.Close)

		db, err := memory.New()
		require.NoError(t, err)
		_, handler, err := NewAuthHandler(&backend.Backend{DB: db}, NewTokenManager("k", time.Hour), Config{
			GitHubClientID:            "client-id",
			GitHubRedirectURL:         "http://localhost/auth/github/callback",
			GitHubCallbackRedirectURL: "http://localhost/dashboard",
			GitHubAuthURL:             github.URL + "/authorize",
			GitHubTokenURL:            github.URL + "/token",
			GitHubUserURL:             github.URL + "/user",
		})
		require.NoError(t, err)

		resp := signInWithGitHub(t, handler)
		assert.Equal(t, loginErrorProvider, loginErrorOf(t, resp))
		assert.False(t, hasSessionCookie(resp))
	})

	t.Run("rejects a login whose name a local user holds", func(t *testing.T) {
		handler, be := newGitHubAuthHandler(t, "octo-local")
		_, err := be.DB.CreateUserInfo(t.Context(), "octo-local", "hashed-password")
		require.NoError(t, err)

		resp := signInWithGitHub(t, handler)
		assert.Equal(t, loginErrorUsernameTaken, loginErrorOf(t, resp))
		for _, c := range resp.Cookies() {
			assert.NotEqual(t, types.SessionKey, c.Name, "issued a session cookie")
		}
	})
}

// hasSessionCookie reports whether the response sets the session cookie.
func hasSessionCookie(resp *http.Response) bool {
	for _, c := range resp.Cookies() {
		if c.Name == types.SessionKey && c.Value != "" {
			return true
		}
	}
	return false
}

// loginErrorOf returns the login error code with which the response sends the
// browser back to the dashboard, or "" if it does not.
func loginErrorOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	if resp.StatusCode != http.StatusSeeOther {
		return ""
	}

	location, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	return location.Query().Get(loginErrorParam)
}

// requireSignedIn checks that the response signs the browser in: a 303 to the
// dashboard with a session cookie and no login error. A failed login answers
// 303 too, so the status alone does not tell them apart.
func requireSignedIn(t *testing.T, resp *http.Response, msgAndArgs ...any) {
	t.Helper()
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, msgAndArgs...)
	require.Empty(t, loginErrorOf(t, resp), msgAndArgs...)
	require.True(t, hasSessionCookie(resp), msgAndArgs...)
}

func TestLoginError(t *testing.T) {
	t.Run("keeps the query of the dashboard URL", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{err: errors.New("unavailable")})
		manager.loginRedirectURL = "http://localhost/dashboard?next=/projects;tab=members&theme=dark"

		resp := signInWithFake(t, manager, "")
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		location, err := url.Parse(resp.Header.Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, "/dashboard", location.Path)
		assert.Equal(t, "next=/projects;tab=members&theme=dark&login_error="+loginErrorProvider, location.RawQuery,
			"the configured query is kept byte for byte, as after a successful login")
		assert.Equal(t, loginErrorProvider, location.Query().Get(loginErrorParam))
	})

	t.Run("answers the error itself without a dashboard to go back to", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{
			err: errors.New("identity source at 10.0.0.1 refused the client"),
		})
		manager.loginRedirectURL = ""

		resp := signInWithFake(t, manager, "")
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.False(t, hasSessionCookie(resp))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "10.0.0.1")
	})
}

func TestGitHubProviderErrors(t *testing.T) {
	t.Run("keeps the status of a refused user request", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "t", "token_type": "bearer"})
		})
		mux.HandleFunc("/user", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "API rate limit exceeded"})
		})
		github := httptest.NewServer(mux)
		t.Cleanup(github.Close)

		provider := newGitHubProvider(Config{
			GitHubClientID: "client-id",
			GitHubTokenURL: github.URL + "/token",
			GitHubUserURL:  github.URL + "/user",
		})
		_, err := provider.Callback(
			t.Context(),
			httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=code&state=s", nil),
			func(string) bool { return true },
		)
		assert.ErrorIs(t, err, errGitHubUserRequest)
		assert.ErrorContains(t, err, "403")
	})
}

func TestProviderRoutes(t *testing.T) {
	t.Run("rejects a callback whose state was not issued", func(t *testing.T) {
		handler, _, tokenRequests := newCountingGitHubAuthHandler(t, "octocat")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(
			http.MethodGet,
			"/auth/github/callback?code=code&state=forged",
			nil,
		))
		assert.Equal(t, loginErrorInvalidState, loginErrorOf(t, rec.Result()))
		assert.False(t, hasSessionCookie(rec.Result()))
		assert.Zero(t, tokenRequests.Load(), "exchanged the code before checking the state")
	})

	t.Run("rejects a state used twice", func(t *testing.T) {
		handler, _ := newGitHubAuthHandler(t, "octocat")

		login := httptest.NewRecorder()
		handler.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/github/login", nil))
		location, err := url.Parse(login.Header().Get("Location"))
		require.NoError(t, err)
		state := location.Query().Get("state")
		callbackURL := "/auth/github/callback?code=code&state=" + url.QueryEscape(state)

		first := httptest.NewRecorder()
		handler.ServeHTTP(first, withStateCookie(httptest.NewRequest(http.MethodGet, callbackURL, nil), state))
		requireSignedIn(t, first.Result())

		second := httptest.NewRecorder()
		handler.ServeHTTP(second, withStateCookie(httptest.NewRequest(http.MethodGet, callbackURL, nil), state))
		assert.Equal(t, loginErrorInvalidState, loginErrorOf(t, second.Result()))
	})

	t.Run("answers not found for an unknown provider", func(t *testing.T) {
		handler, _ := newGitHubAuthHandler(t, "octocat")

		for _, path := range []string{"/auth/unknown/login", "/auth/unknown/callback", "/auth//login"} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			assert.Equal(t, http.StatusNotFound, rec.Code, path)
		}
	})

	t.Run("refuses an identity from a provider that skipped the state", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{
			skipState: true,
			identity:  &Identity{Subject: "careless-user-id", Username: "careless-user"},
		})

		resp := signInWithFake(t, manager, "")
		assert.Equal(t, loginErrorInvalidState, loginErrorOf(t, resp))
		assert.False(t, hasSessionCookie(resp))
	})

	t.Run("rejects a state issued for another provider", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{identity: fakeUser()})
		manager.providers["other"] = &fakeProvider{identity: &Identity{Subject: "other-user-id", Username: "other-user"}}

		login := httptest.NewRecorder()
		manager.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/other/login", nil))
		location, err := url.Parse(login.Header().Get("Location"))
		require.NoError(t, err)

		resp := signInWithFake(t, manager, location.Query().Get("state"))
		assert.Equal(t, loginErrorInvalidState, loginErrorOf(t, resp))
		assert.False(t, hasSessionCookie(resp))
	})

	t.Run("rejects an expired state", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{identity: fakeUser()})
		manager.stateStore.Set("stale", loginState{route: "fake", issuedAt: time.Now().Add(-stateTTL)})

		resp := fakeCallback(manager, "stale", "stale")
		assert.Equal(t, loginErrorInvalidState, loginErrorOf(t, resp))
	})

	t.Run("rejects a callback from a browser that did not start the login", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{identity: fakeUser()})

		login := httptest.NewRecorder()
		manager.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/fake/login", nil))
		location, err := url.Parse(login.Header().Get("Location"))
		require.NoError(t, err)
		state := location.Query().Get("state")

		for _, browserState := range []string{"", "another-login"} {
			resp := fakeCallback(manager, state, browserState)
			assert.Equal(t, loginErrorInvalidState, loginErrorOf(t, resp), "browser state %q", browserState)
			assert.False(t, hasSessionCookie(resp))
		}
	})

	t.Run("sets a state cookie a broker's cross-site post carries", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{identity: fakeUser()})

		login := httptest.NewRecorder()
		manager.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/fake/login", nil))
		var cookie *http.Cookie
		for _, c := range login.Result().Cookies() {
			if c.Name == stateCookieName {
				cookie = c
			}
		}
		require.NotNil(t, cookie)
		assert.True(t, cookie.HttpOnly)
		assert.True(t, cookie.Secure)
		assert.Equal(t, http.SameSiteNoneMode, cookie.SameSite)
		assert.Equal(t, "/", cookie.Path, "the __Host- prefix requires Path=/")
		assert.Empty(t, cookie.Domain, "the __Host- prefix requires a host-only cookie")
	})

	t.Run("clears the state cookie at the callback", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{identity: fakeUser()})

		resp := signInWithFake(t, manager, "")
		requireSignedIn(t, resp)
		var cleared *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == stateCookieName {
				cleared = c
			}
		}
		require.NotNil(t, cleared)
		assert.Negative(t, cleared.MaxAge)
		assert.True(t, cleared.Secure)
		assert.Equal(t, "/", cleared.Path)
	})

	t.Run("refuses a login while too many are pending", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{identity: fakeUser()})
		for i := range maxPendingLogins {
			manager.stateStore.Set(fmt.Sprintf("pending-%d", i), loginState{route: "fake", issuedAt: time.Now()})
		}

		login := httptest.NewRecorder()
		manager.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/fake/login", nil))
		assert.Equal(t, loginErrorBusy, loginErrorOf(t, login.Result()))
	})

	t.Run("keeps details of a state error out of the response", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{
			err: fmt.Errorf("%w: key secret-kid unknown", errInvalidState),
		})

		resp := signInWithFake(t, manager, "")
		assert.Equal(t, loginErrorInvalidState, loginErrorOf(t, resp))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "secret-kid")
	})

	t.Run("keeps provider error details out of the response", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{
			err: errors.New("identity source at 10.0.0.1 refused the client"),
		})

		resp := signInWithFake(t, manager, "")
		assert.Equal(t, loginErrorProvider, loginErrorOf(t, resp))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "10.0.0.1")
		assert.False(t, hasSessionCookie(resp))
	})

	t.Run("refuses an identity without a subject or username", func(t *testing.T) {
		for _, identity := range []*Identity{{}, {Username: "fake-user"}, {Subject: "fake-user-id"}} {
			manager := newFakeProviderManager(t, &fakeProvider{identity: identity})

			resp := signInWithFake(t, manager, "")
			assert.Equal(t, loginErrorProvider, loginErrorOf(t, resp), "%+v", identity)
			assert.False(t, hasSessionCookie(resp))
		}
	})

	t.Run("signs a user of a registered provider in", func(t *testing.T) {
		manager := newFakeProviderManager(t, &fakeProvider{identity: fakeUser()})

		resp := signInWithFake(t, manager, "")
		requireSignedIn(t, resp)
		assert.True(t, hasSessionCookie(resp))

		user, err := manager.be.DB.FindUserInfoByName(t.Context(), "fake-user")
		require.NoError(t, err)
		assert.Equal(t, "fake", user.AuthProvider)
	})
}

// fakeUser returns the identity of the user the fake provider signs in.
func fakeUser() *Identity {
	return &Identity{Subject: "fake-user-id", Username: "fake-user"}
}

// fakeProvider is a provider whose callback answers with the given identity
// or error. It reads the state from the query like GitHub.
type fakeProvider struct {
	identity  *Identity
	err       error
	skipState bool
}

func (p *fakeProvider) Name() string { return "fake" }

func (p *fakeProvider) LoginURL(state string) string {
	return "http://localhost/fake-login?state=" + url.QueryEscape(state)
}

func (p *fakeProvider) Callback(
	_ context.Context,
	r *http.Request,
	consumeState func(string) bool,
) (*Identity, error) {
	if !p.skipState && !consumeState(r.URL.Query().Get("state")) {
		return nil, errInvalidState
	}
	return p.identity, p.err
}

// newFakeProviderManager returns an auth manager on a memory backend with the
// given provider registered as the "fake" route.
func newFakeProviderManager(t *testing.T, provider Provider) *AuthManager {
	db, err := memory.New()
	require.NoError(t, err)
	return &AuthManager{
		providers:        map[string]Provider{"fake": provider},
		loginRedirectURL: "http://localhost/dashboard",
		be:               &backend.Backend{DB: db},
		tokenManager:     NewTokenManager("test-secret-key", time.Hour),
		stateStore:       cmap.New[string, loginState](),
	}
}

// signInWithFake starts a login on the fake route and sends its callback. An
// empty state means the state the login issued.
func signInWithFake(t *testing.T, manager *AuthManager, state string) *http.Response {
	login := httptest.NewRecorder()
	manager.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/fake/login", nil))
	require.Equal(t, http.StatusTemporaryRedirect, login.Code)

	if state == "" {
		location, err := url.Parse(login.Header().Get("Location"))
		require.NoError(t, err)
		state = location.Query().Get("state")
	}

	return fakeCallback(manager, state, state)
}

// fakeCallback sends the callback of the fake route with the given state,
// from a browser whose state cookie holds browserState.
func fakeCallback(manager *AuthManager, state, browserState string) *http.Response {
	r := httptest.NewRequest(http.MethodGet, "/auth/fake/callback?state="+url.QueryEscape(state), nil)
	if browserState != "" {
		r = withStateCookie(r, browserState)
	}

	callback := httptest.NewRecorder()
	manager.ServeHTTP(callback, r)
	return callback.Result()
}

func TestPasswordLogin(t *testing.T) {
	handler, be := newGitHubAuthHandler(t, "octocat")
	hashed, err := database.HashedPassword("correct-password")
	require.NoError(t, err)
	_, err = be.DB.CreateUserInfo(t.Context(), "alice", hashed)
	require.NoError(t, err)

	login := func(username, password string) *http.Response {
		body, err := json.Marshal(map[string]string{"username": username, "password": password})
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(body)))
		return rec.Result()
	}
	bodyOf := func(resp *http.Response) string {
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return string(body)
	}

	t.Run("signs a user with the right password in", func(t *testing.T) {
		resp := login("alice", "correct-password")
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.True(t, hasSessionCookie(resp))
	})

	t.Run("answers an unknown user like a wrong password", func(t *testing.T) {
		unknown := login("no-such-user", "correct-password")
		wrong := login("alice", "wrong-password")

		assert.Equal(t, http.StatusUnauthorized, unknown.StatusCode)
		assert.Equal(t, http.StatusUnauthorized, wrong.StatusCode)
		assert.Equal(t, bodyOf(wrong), bodyOf(unknown))
		assert.False(t, hasSessionCookie(unknown))
		assert.False(t, hasSessionCookie(wrong))
	})
}
