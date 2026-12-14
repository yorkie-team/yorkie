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
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
	pkgtypes "github.com/yorkie-team/yorkie/pkg/types"
	"github.com/yorkie-team/yorkie/pkg/webhook"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/cache"
)

// webhookStub answers every request with the given status and counts calls.
// started and block, when set before the first request, let a test hold an
// answer in flight. It also keeps the last request's signature and body, so
// a test can check what was signed.
type webhookStub struct {
	status  atomic.Int32
	calls   atomic.Int32
	started chan struct{}
	block   chan struct{}

	mu        sync.Mutex
	signature string
	body      []byte
	subject   string
}

// setSubject makes the stub answer with the given subject.
func (s *webhookStub) setSubject(subject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subject = subject
}

// lastRequest returns the signature header and body of the last request.
func (s *webhookStub) lastRequest() (string, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signature, s.body
}

func (s *webhookStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.calls.Add(1)

	body, err := io.ReadAll(r.Body)
	if err == nil {
		s.mu.Lock()
		s.signature, s.body = r.Header.Get("X-Signature-256"), body
		s.mu.Unlock()
	}

	if s.started != nil {
		s.started <- struct{}{}
	}
	if s.block != nil {
		<-s.block
	}
	status := int(s.status.Load())
	s.mu.Lock()
	subject := s.subject
	s.mu.Unlock()
	w.WriteHeader(status)
	_, _ = (&types.AuthWebhookResponse{Allowed: status == http.StatusOK, Subject: subject}).Write(w)
}

func newWebhookTest(t *testing.T) (*backend.Backend, *types.Project, *webhookStub) {
	return newWebhookTestWithConfig(t, &backend.Config{})
}

func newWebhookTestWithConfig(
	t *testing.T,
	conf *backend.Config,
) (*backend.Backend, *types.Project, *webhookStub) {
	stub := &webhookStub{}
	stub.status.Store(http.StatusOK)
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)

	caches, err := cache.New(cache.Options{
		AuthWebhookCacheSize:         100,
		AuthWebhookCacheTTL:          time.Minute,
		SnapshotCacheSize:            1,
		ChannelSessionCountCacheSize: 1,
		ChannelSessionCountCacheTTL:  time.Minute,
	})
	require.NoError(t, err)
	client := webhook.NewClient[types.AuthWebhookRequest, types.AuthWebhookResponse](false)
	t.Cleanup(client.Close)

	project := &types.Project{
		PublicKey:                  "public-key",
		SecretKey:                  "secret-key",
		AuthWebhookURL:             srv.URL,
		AuthWebhookMethods:         []string{string(types.Watch)},
		AuthWebhookMaxRetries:      10,
		AuthWebhookMinWaitInterval: "1ms",
		AuthWebhookMaxWaitInterval: "1ms",
		AuthWebhookRequestTimeout:  "1s",
	}
	return &backend.Backend{Config: conf, Cache: caches, AuthWebhookClient: client}, project, stub
}

func watchOf(keys ...string) *types.AccessInfo {
	attrs := make([]types.AccessAttribute, len(keys))
	for i, k := range keys {
		attrs[i] = types.AccessAttribute{Key: k, Verb: types.Read}
	}
	return &types.AccessInfo{Method: types.Watch, Attributes: attrs}
}

// webhookCacheKey returns the key verifyAccess caches the given access under.
func webhookCacheKey(t *testing.T, prj *types.Project, token string, access *types.AccessInfo) string {
	body, err := json.Marshal(types.AuthWebhookRequest{
		Token: token, Method: access.Method, Attributes: access.Attributes,
	})
	require.NoError(t, err)
	return generateCacheKey(prj.PublicKey, body)
}

func TestVerifyAccessSignsRequest(t *testing.T) {
	ctx := context.Background()

	// signatureOf returns the header the receiver expects over the body.
	signatureOf := func(key string, body []byte) string {
		mac := hmac.New(sha256.New, []byte(key))
		_, err := mac.Write(body)
		require.NoError(t, err)
		return fmt.Sprintf("sha256=%s", hex.EncodeToString(mac.Sum(nil)))
	}

	t.Run("the request is signed with the project's secret key", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		access := watchOf("doc-1")

		require.NoError(t, verifyAccess(ctx, be, project, "alice", access, false))

		signature, body := stub.lastRequest()
		assert.Equal(t, signatureOf(project.SecretKey, body), signature,
			"a receiver that verifies the event webhook must accept this one too")
		assert.NotEmpty(t, body)
	})

	t.Run("a recheck is signed as well", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)

		require.NoError(t, verifyAccess(ctx, be, project, "alice", watchOf("doc-1"), true))

		signature, body := stub.lastRequest()
		assert.Equal(t, signatureOf(project.SecretKey, body), signature)
	})
}

func TestVerifyAccessCacheDrop(t *testing.T) {
	ctx := context.Background()

	t.Run("an answer a drop overtook is not cached", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		stub.started, stub.block = make(chan struct{}), make(chan struct{})
		access := watchOf("doc-1")

		done := make(chan error, 1)
		go func() { done <- verifyAccess(ctx, be, project, "alice", access, false) }()

		// The revocation lands while the webhook is still answering under the
		// policy it is revoking.
		<-stub.started
		DropCachedDecisions(be, project, nil)
		close(stub.block)
		require.NoError(t, <-done)

		assert.False(t, be.Cache.AuthWebhook.Contains(webhookCacheKey(t, project, "alice", access)),
			"caching it would hand the dropped decision to the next access")
	})

	t.Run("an answer the webhook gave after a drop is cached", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		access := watchOf("doc-1")

		DropCachedDecisions(be, project, nil)
		require.NoError(t, verifyAccess(ctx, be, project, "alice", access, false))

		assert.True(t, be.Cache.AuthWebhook.Contains(webhookCacheKey(t, project, "alice", access)))
		require.NoError(t, verifyAccess(ctx, be, project, "alice", access, false))
		assert.Equal(t, int32(1), stub.calls.Load())
	})
}

func TestRecheckAccess(t *testing.T) {
	ctx := context.Background()

	t.Run("ignores a cached allow that predates the change", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		access := watchOf("doc-1")

		// An allow is cached under the old policy, then the policy changes.
		require.NoError(t, verifyAccess(ctx, be, project, "alice", access, false))
		stub.status.Store(http.StatusForbidden)
		require.NoError(t, verifyAccess(ctx, be, project, "alice", access, false),
			"an ordinary check is still served from the cache")

		err := RecheckAccess(ctx, be, project, "alice", access)

		assert.ErrorIs(t, err, ErrPermissionDenied)
		assert.ErrorIs(t, verifyAccess(ctx, be, project, "alice", access, false), ErrPermissionDenied,
			"the recheck's answer replaces the stale one in the cache")
	})

	t.Run("asks once instead of using the project's retries", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		stub.status.Store(http.StatusServiceUnavailable)

		err := RecheckAccess(ctx, be, project, "alice", watchOf("doc-1"))

		assert.Error(t, err)
		assert.Equal(t, int32(1), stub.calls.Load())
	})

	t.Run("skips methods the project does not protect", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		project.AuthWebhookMethods = nil

		assert.NoError(t, RecheckAccess(ctx, be, project, "alice", watchOf("doc-1")))
		assert.Equal(t, int32(0), stub.calls.Load())
	})
}

func TestDropCachedDecisions(t *testing.T) {
	be, project, _ := newWebhookTest(t)
	other := *project
	other.PublicKey = "other-key"
	allow := pkgtypes.Pair[int, *types.AuthWebhookResponse]{
		First: http.StatusOK, Second: &types.AuthWebhookResponse{Allowed: true},
	}
	cacheKey := func(prj *types.Project, token string, keys ...string) string {
		access := watchOf(keys...)
		// The same encoding verifyAccess caches under.
		body, err := json.Marshal(types.AuthWebhookRequest{
			Token: token, Method: access.Method, Attributes: access.Attributes,
		})
		require.NoError(t, err)
		return generateCacheKey(prj.PublicKey, body)
	}
	fill := func() {
		be.Cache.AuthWebhook.Purge()
		for _, k := range []string{
			cacheKey(project, "alice", "doc-1"),
			cacheKey(project, "alice", "doc-1", "room-1"),
			cacheKey(project, "alice", "doc-10"),
			cacheKey(&other, "alice", "doc-1"),
		} {
			be.Cache.AuthWebhook.Add(k, allow)
		}
	}

	t.Run("drops only decisions about the keys", func(t *testing.T) {
		fill()
		assert.Equal(t, 2, DropCachedDecisions(be, project, []string{"doc-1"}))
		assert.True(t, be.Cache.AuthWebhook.Contains(cacheKey(project, "alice", "doc-10")))
		assert.True(t, be.Cache.AuthWebhook.Contains(cacheKey(&other, "alice", "doc-1")))
	})

	t.Run("drops every decision of the project without keys", func(t *testing.T) {
		fill()
		assert.Equal(t, 3, DropCachedDecisions(be, project, nil))
		assert.True(t, be.Cache.AuthWebhook.Contains(cacheKey(&other, "alice", "doc-1")))
	})
}

func TestAuthWebhookCacheDisabledAfterRevocation(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name       string
		disabled   bool
		wantCalls  int32
		wantDenied bool
	}{
		{name: "explicitly disabled", disabled: true, wantCalls: 2, wantDenied: true},
		{name: "enabled cache serves the cached decision", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, project, stub := newWebhookTestWithConfig(
				t,
				&backend.Config{AuthWebhookCacheDisabled: tc.disabled},
			)
			access := watchOf("doc-1")

			require.NoError(t, verifyAccess(ctx, be, project, "alice", access, false))
			assert.Equal(t, !tc.disabled,
				be.Cache.AuthWebhook.Contains(webhookCacheKey(t, project, "alice", access)))

			stub.status.Store(http.StatusForbidden)
			err := verifyAccess(ctx, be, project, "alice", access, false)
			if tc.wantDenied {
				require.ErrorIs(t, err, ErrPermissionDenied)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantCalls, stub.calls.Load())
		})
	}

	t.Run("a recheck still asks the webhook and caches nothing", func(t *testing.T) {
		be, project, stub := newWebhookTestWithConfig(
			t,
			&backend.Config{AuthWebhookCacheDisabled: true},
		)
		access := watchOf("doc-1")
		stub.status.Store(http.StatusForbidden)

		assert.ErrorIs(t, RecheckAccess(ctx, be, project, "alice", access), ErrPermissionDenied)
		assert.Equal(t, int32(1), stub.calls.Load())
		assert.False(t, be.Cache.AuthWebhook.Contains(webhookCacheKey(t, project, "alice", access)))
	})

	t.Run("a drop has nothing to drop", func(t *testing.T) {
		be, project, _ := newWebhookTestWithConfig(
			t,
			&backend.Config{AuthWebhookCacheDisabled: true},
		)
		gen := currentCacheGen()

		assert.Equal(t, 0, DropCachedDecisions(be, project, nil))
		assert.Equal(t, gen, currentCacheGen())
	})
}

func TestVerifyAccessSubject(t *testing.T) {
	ctx := context.Background()

	t.Run("an allowing answer returns its subject", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		stub.setSubject("user:42")

		subject, err := verifyAccessWithSubject(ctx, be, project, "alice", watchOf("doc-1"), false)
		require.NoError(t, err)
		assert.Equal(t, "user:42", subject)
	})

	t.Run("an answer without a subject returns an empty one", func(t *testing.T) {
		be, project, _ := newWebhookTest(t)

		subject, err := verifyAccessWithSubject(ctx, be, project, "alice", watchOf("doc-1"), false)
		require.NoError(t, err)
		assert.Empty(t, subject)
	})

	t.Run("the subject is cached with the decision", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		stub.setSubject("user:42")
		access := watchOf("doc-1")

		_, err := verifyAccessWithSubject(ctx, be, project, "alice", access, false)
		require.NoError(t, err)
		stub.setSubject("user:43")

		subject, err := verifyAccessWithSubject(ctx, be, project, "alice", access, false)
		require.NoError(t, err)
		assert.Equal(t, "user:42", subject)
		assert.Equal(t, int32(1), stub.calls.Load())
	})

	t.Run("a subject at the limit is accepted", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		limit := strings.Repeat("a", types.MaxAuthWebhookSubjectLen)
		stub.setSubject(limit)

		subject, err := verifyAccessWithSubject(ctx, be, project, "alice", watchOf("doc-1"), false)
		require.NoError(t, err)
		assert.Equal(t, limit, subject)
	})

	t.Run("a too long subject makes the answer invalid and is not cached", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		stub.setSubject(strings.Repeat("a", types.MaxAuthWebhookSubjectLen+1))
		access := watchOf("doc-1")

		_, err := verifyAccessWithSubject(ctx, be, project, "alice", access, false)
		assert.ErrorIs(t, err, types.ErrInvalidWebhookResponse)
		_, cached := be.Cache.AuthWebhook.Get(webhookCacheKey(t, project, "alice", access))
		assert.False(t, cached)

		stub.setSubject("user:42")
		subject, err := verifyAccessWithSubject(ctx, be, project, "alice", access, false)
		require.NoError(t, err)
		assert.Equal(t, "user:42", subject)
	})

	t.Run("a denying answer ignores its subject", func(t *testing.T) {
		be, project, stub := newWebhookTest(t)
		stub.status.Store(http.StatusForbidden)
		stub.setSubject(strings.Repeat("a", types.MaxAuthWebhookSubjectLen+1))

		subject, err := verifyAccessWithSubject(ctx, be, project, "alice", watchOf("doc-1"), false)
		assert.ErrorIs(t, err, ErrPermissionDenied)
		assert.Empty(t, subject)
	})
}
