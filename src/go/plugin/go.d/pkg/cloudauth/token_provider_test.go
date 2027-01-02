// SPDX-License-Identifier: GPL-3.0-or-later

package cloudauth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeTokenCredential struct {
	getToken func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error)
}

func (f fakeTokenCredential) GetToken(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return f.getToken(ctx, opts)
}

func TestNewTokenProviderValidation(t *testing.T) {
	_, err := NewTokenProvider(nil, []string{"scope"}, time.Minute)
	require.Error(t, err)

	cred := fakeTokenCredential{
		getToken: func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
			return azcore.AccessToken{}, nil
		},
	}
	_, err = NewTokenProvider(cred, nil, time.Minute)
	require.Error(t, err)
}

func TestNewTokenProviderDefaultsRefreshMarginWhenNonPositive(t *testing.T) {
	cred := fakeTokenCredential{
		getToken: func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
			return azcore.AccessToken{}, nil
		},
	}

	p, err := NewTokenProvider(cred, []string{"scope"}, 0)
	require.NoError(t, err)
	assert.Equal(t, DefaultTokenRefreshMargin, p.refreshMargin)

	p, err = NewTokenProvider(cred, []string{"scope"}, -1*time.Minute)
	require.NoError(t, err)
	assert.Equal(t, DefaultTokenRefreshMargin, p.refreshMargin)
}

func TestTokenProviderCachesToken(t *testing.T) {
	baseNow := time.Date(2026, time.March, 6, 10, 0, 0, 0, time.UTC)
	calls := 0
	cred := fakeTokenCredential{
		getToken: func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
			calls++
			return azcore.AccessToken{
				Token:     "token-1",
				ExpiresOn: baseNow.Add(30 * time.Minute),
			}, nil
		},
	}

	p, err := NewTokenProvider(cred, []string{"scope"}, 5*time.Minute)
	require.NoError(t, err)
	p.now = func() time.Time { return baseNow }

	token, expiry, err := p.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	assert.Equal(t, baseNow.Add(30*time.Minute), expiry)

	token, _, err = p.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = p.Token(canceled)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, calls)
}

type tokenResult struct {
	token  string
	expiry time.Time
	err    error
}

func requestToken(ctx context.Context, p *TokenProvider) <-chan tokenResult {
	result := make(chan tokenResult, 1)
	go func() {
		token, expiry, err := p.Token(ctx)
		result <- tokenResult{token, expiry, err}
	}()
	return result
}

type credentialResponse struct {
	token      string
	expiry     time.Time
	err        error
	panicValue any
}

type blockingCredential struct {
	mu        sync.Mutex
	calls     int
	started   chan struct{}
	release   chan struct{}
	gateCall  int
	responses []credentialResponse
}

func newBlockingCredential(gateCall int, responses ...credentialResponse) *blockingCredential {
	return &blockingCredential{
		started:   make(chan struct{}),
		release:   make(chan struct{}),
		gateCall:  gateCall,
		responses: responses,
	}
}

func (c *blockingCredential) GetToken(ctx context.Context, _ policy.TokenRequestOptions) (azcore.AccessToken, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.mu.Unlock()

	resp := c.response(call)
	if call == c.gateCall {
		close(c.started)
		select {
		case <-c.release:
		case <-ctx.Done():
			return azcore.AccessToken{}, ctx.Err()
		}
	}
	if resp.panicValue != nil {
		panic(resp.panicValue)
	}
	return azcore.AccessToken{Token: resp.token, ExpiresOn: resp.expiry}, resp.err
}

func (c *blockingCredential) response(call int) credentialResponse {
	idx := call - 1
	if idx >= len(c.responses) {
		idx = len(c.responses) - 1
	}
	return c.responses[idx]
}

func (c *blockingCredential) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func newTestTokenProvider(t *testing.T, cred azcore.TokenCredential, refreshMargin time.Duration) *TokenProvider {
	t.Helper()
	p, err := NewTokenProvider(cred, []string{"scope"}, refreshMargin)
	require.NoError(t, err)
	return p
}

func startTokenOwner(t *testing.T, p *TokenProvider) <-chan tokenResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return requestToken(ctx, p)
}

func startTokenWaiters(t *testing.T, p *TokenProvider, count int) []<-chan tokenResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	waiters := make([]<-chan tokenResult, count)
	for i := range waiters {
		waiters[i] = requestToken(ctx, p)
	}
	return waiters
}

func TestTokenProviderWaiters(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	expires := time.Now().Add(time.Hour)
	calls := 0
	cred := fakeTokenCredential{getToken: func(ctx context.Context, _ policy.TokenRequestOptions) (azcore.AccessToken, error) {
		calls++
		if calls == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return azcore.AccessToken{}, ctx.Err()
			}
		}
		return azcore.AccessToken{Token: "shared", ExpiresOn: expires}, nil
	}}
	p, err := NewTokenProvider(cred, []string{"scope"}, time.Minute)
	require.NoError(t, err)

	ownerCtx, stopOwner := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopOwner()
	owner := requestToken(ownerCtx, p)
	<-started
	live := requestToken(t.Context(), p)
	waitCtx, cancelWaiter := context.WithCancel(t.Context())
	defer cancelWaiter()
	waiter := requestToken(waitCtx, p)

	shortCtx, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	_, _, err = p.Token(shortCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	cancelWaiter()
	require.ErrorIs(t, (<-waiter).err, context.Canceled)

	close(release)
	want := tokenResult{token: "shared", expiry: expires}
	assert.Equal(t, want, <-owner)
	assert.Equal(t, want, <-live)
	assert.Equal(t, 1, calls)
}

func TestTokenProviderWaiterRefreshesAfterOwnerCancellation(t *testing.T) {
	started := make(chan struct{})
	calls := 0
	cred := fakeTokenCredential{getToken: func(ctx context.Context, _ policy.TokenRequestOptions) (azcore.AccessToken, error) {
		calls++
		if calls == 1 {
			close(started)
			<-ctx.Done()
			return azcore.AccessToken{}, ctx.Err()
		}
		return azcore.AccessToken{Token: "new", ExpiresOn: time.Now().Add(time.Hour)}, nil
	}}
	p, err := NewTokenProvider(cred, []string{"scope"}, time.Minute)
	require.NoError(t, err)

	ownerCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	owner := requestToken(ownerCtx, p)
	<-started
	stop := time.AfterFunc(20*time.Millisecond, cancel)
	defer stop.Stop()
	token, _, err := p.Token(t.Context())
	assert.ErrorIs(t, ownerCtx.Err(), context.Canceled, "the live caller waits for the owner's refresh")
	require.ErrorIs(t, (<-owner).err, context.Canceled)
	require.NoError(t, err)
	assert.Equal(t, "new", token)
	assert.Equal(t, 2, calls)
}

func TestTokenProviderRefreshesNearExpiry(t *testing.T) {
	baseNow := time.Date(2026, time.March, 6, 10, 0, 0, 0, time.UTC)
	currentNow := baseNow
	calls := 0

	cred := fakeTokenCredential{
		getToken: func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
			calls++
			return azcore.AccessToken{
				Token:     "token-" + string(rune('0'+calls)),
				ExpiresOn: currentNow.Add(10 * time.Minute),
			}, nil
		},
	}

	p, err := NewTokenProvider(cred, []string{"scope"}, 5*time.Minute)
	require.NoError(t, err)
	p.now = func() time.Time { return currentNow }

	first, _, err := p.Token(context.Background())
	require.NoError(t, err)

	// Past expiry-refresh boundary: now + margin >= cached expiry.
	currentNow = baseNow.Add(6 * time.Minute)
	second, _, err := p.Token(context.Background())
	require.NoError(t, err)

	assert.NotEqual(t, first, second)
	assert.Equal(t, 2, calls)
}

func TestTokenProviderReturnsCredentialError(t *testing.T) {
	cred := fakeTokenCredential{
		getToken: func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
			return azcore.AccessToken{}, errors.New("boom")
		},
	}

	p, err := NewTokenProvider(cred, []string{"scope"}, time.Minute)
	require.NoError(t, err)

	_, _, err = p.Token(context.Background())
	require.Error(t, err)
}

func TestTokenProviderFallsBackOnRefreshFailure(t *testing.T) {
	baseNow := time.Date(2026, time.March, 6, 10, 0, 0, 0, time.UTC)
	currentNow := baseNow
	calls := 0

	cred := fakeTokenCredential{
		getToken: func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
			calls++
			if calls == 1 {
				return azcore.AccessToken{
					Token:     "good-token",
					ExpiresOn: baseNow.Add(10 * time.Minute),
				}, nil
			}
			return azcore.AccessToken{}, errors.New("transient failure")
		},
	}

	p, err := NewTokenProvider(cred, []string{"scope"}, 5*time.Minute)
	require.NoError(t, err)
	p.now = func() time.Time { return currentNow }

	// First call succeeds
	token, _, err := p.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "good-token", token)

	// Advance into refresh margin but before expiry
	currentNow = baseNow.Add(6 * time.Minute)
	token, _, err = p.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "good-token", token)

	// Advance past expiry — should error since no valid cache
	currentNow = baseNow.Add(11 * time.Minute)
	_, _, err = p.Token(context.Background())
	require.Error(t, err)
}

func TestTokenProviderDoesNotFallbackToExpiredTokenAfterSlowRefreshFailure(t *testing.T) {
	baseNow := time.Date(2026, time.March, 6, 10, 0, 0, 0, time.UTC)
	currentNow := baseNow
	calls := 0

	cred := fakeTokenCredential{
		getToken: func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
			calls++
			if calls == 1 {
				return azcore.AccessToken{
					Token:     "good-token",
					ExpiresOn: baseNow.Add(10 * time.Minute),
				}, nil
			}

			// Simulate a slow refresh attempt that crosses token expiry before failing.
			currentNow = baseNow.Add(11 * time.Minute)
			return azcore.AccessToken{}, errors.New("slow refresh failure")
		},
	}

	p, err := NewTokenProvider(cred, []string{"scope"}, 5*time.Minute)
	require.NoError(t, err)
	p.now = func() time.Time { return currentNow }

	// Seed cache.
	token, _, err := p.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "good-token", token)

	// Enter refresh window while token is still valid.
	currentNow = baseNow.Add(6 * time.Minute)

	// Refresh fails after cache has expired in wall-clock time.
	_, _, err = p.Token(context.Background())
	require.Error(t, err)
	assert.Equal(t, 2, calls)
}

func TestTokenProviderReturnsCachedTokenDuringRefresh(t *testing.T) {
	baseNow := time.Date(2026, time.March, 6, 10, 0, 0, 0, time.UTC)
	currentNow := baseNow
	cred := newBlockingCredential(2,
		credentialResponse{token: "cached", expiry: baseNow.Add(10 * time.Minute)},
		credentialResponse{token: "refreshed", expiry: baseNow.Add(30 * time.Minute)},
	)
	p := newTestTokenProvider(t, cred, 5*time.Minute)
	p.now = func() time.Time { return currentNow }

	token, _, err := p.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, "cached", token)

	currentNow = baseNow.Add(6 * time.Minute)
	owner := startTokenOwner(t, p)
	<-cred.started

	callCtx, stopCall := context.WithTimeout(t.Context(), time.Second)
	defer stopCall()
	token, expiry, err := p.Token(callCtx)
	require.NoError(t, err)
	assert.Equal(t, "cached", token)
	assert.Equal(t, baseNow.Add(10*time.Minute), expiry)
	assert.Equal(t, 2, cred.callCount())

	close(cred.release)
	assert.Equal(t, tokenResult{token: "refreshed", expiry: baseNow.Add(30 * time.Minute)}, <-owner)
	assert.Equal(t, 2, cred.callCount())
}

func TestTokenProviderSingleFlightRefresh(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	cred := newBlockingCredential(1, credentialResponse{token: "shared", expiry: expires})
	p := newTestTokenProvider(t, cred, time.Minute)

	owner := startTokenOwner(t, p)
	<-cred.started
	waiters := startTokenWaiters(t, p, 2)
	close(cred.release)

	want := tokenResult{token: "shared", expiry: expires}
	assert.Equal(t, want, <-owner)
	for _, waiter := range waiters {
		assert.Equal(t, want, <-waiter)
	}
	assert.Equal(t, 1, cred.callCount())
}

func TestTokenProviderWaiterRefreshesAfterFailedRefresh(t *testing.T) {
	errTransient := errors.New("transient failure")
	expires := time.Now().Add(time.Hour)
	cred := newBlockingCredential(1,
		credentialResponse{err: errTransient},
		credentialResponse{token: "new", expiry: expires},
	)
	p := newTestTokenProvider(t, cred, time.Minute)

	owner := startTokenOwner(t, p)
	<-cred.started
	waiters := startTokenWaiters(t, p, 2)
	shortCtx, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	_, _, err := p.Token(shortCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	close(cred.release)

	require.ErrorIs(t, (<-owner).err, errTransient)
	want := tokenResult{token: "new", expiry: expires}
	for _, waiter := range waiters {
		assert.Equal(t, want, <-waiter)
	}
	assert.Equal(t, 2, cred.callCount())
}

func TestTokenProviderFallsBackAfterBlockingRefreshFailure(t *testing.T) {
	baseNow := time.Date(2026, time.March, 6, 10, 0, 0, 0, time.UTC)
	currentNow := baseNow
	cred := newBlockingCredential(2,
		credentialResponse{token: "good-token", expiry: baseNow.Add(10 * time.Minute)},
		credentialResponse{err: errors.New("transient failure")},
	)
	p := newTestTokenProvider(t, cred, 5*time.Minute)
	p.now = func() time.Time { return currentNow }

	token, _, err := p.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, "good-token", token)

	currentNow = baseNow.Add(6 * time.Minute)
	refresh := startTokenOwner(t, p)
	<-cred.started
	close(cred.release)
	assert.Equal(t, tokenResult{token: "good-token", expiry: baseNow.Add(10 * time.Minute)}, <-refresh)
	assert.Equal(t, 2, cred.callCount())
}

func TestTokenProviderClearsRefreshAfterPanic(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	cred := newBlockingCredential(1,
		credentialResponse{panicValue: "credential panic"},
		credentialResponse{token: "recovered", expiry: expires},
	)
	p := newTestTokenProvider(t, cred, time.Minute)

	ownerPanic := make(chan any, 1)
	go func() {
		defer func() { ownerPanic <- recover() }()
		_, _, _ = p.Token(t.Context())
	}()
	<-cred.started

	waiterCtx, stopWaiter := context.WithTimeout(t.Context(), time.Second)
	defer stopWaiter()
	waiter := requestToken(waiterCtx, p)
	close(cred.release)

	assert.Equal(t, "credential panic", <-ownerPanic)
	assert.Equal(t, tokenResult{token: "recovered", expiry: expires}, <-waiter)
	assert.Equal(t, 2, cred.callCount())
}
