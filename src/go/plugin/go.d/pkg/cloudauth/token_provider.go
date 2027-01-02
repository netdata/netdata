// SPDX-License-Identifier: GPL-3.0-or-later

package cloudauth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const (
	DefaultTokenRefreshMargin = 5 * time.Minute
)

type TokenProvider struct {
	mu            sync.Mutex
	cred          azcore.TokenCredential
	scopes        []string
	refreshMargin time.Duration
	now           func() time.Time

	cachedToken  string
	cachedExpiry time.Time
	refresh      *tokenRefresh
}

type tokenRefresh struct {
	done   chan struct{}
	token  string
	expiry time.Time
	err    error
}

func NewTokenProvider(cred azcore.TokenCredential, scopes []string, refreshMargin time.Duration) (*TokenProvider, error) {
	if cred == nil {
		return nil, errors.New("token credential is nil")
	}
	if len(scopes) == 0 {
		return nil, errors.New("token scopes are required")
	}
	if slices.Contains(scopes, "") {
		return nil, errors.New("token scopes contain an empty value")
	}
	if refreshMargin <= 0 {
		refreshMargin = DefaultTokenRefreshMargin
	}

	return &TokenProvider{
		cred:          cred,
		scopes:        scopes,
		refreshMargin: refreshMargin,
		now:           time.Now,
	}, nil
}

// Token returns a cached token while it is usable. A refresh is single-flight:
// callers that arrive while a cached token is still valid return it without
// waiting, and callers waiting for a refresh return when their context ends.
func (p *TokenProvider) Token(ctx context.Context) (string, time.Time, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", time.Time{}, err
		}

		p.mu.Lock()
		now := p.now()
		if p.cachedToken != "" && now.Add(p.refreshMargin).Before(p.cachedExpiry) {
			token, expiry := p.cachedToken, p.cachedExpiry
			p.mu.Unlock()
			return token, expiry, nil
		}
		if refresh := p.refresh; refresh != nil {
			if p.cachedToken != "" && now.Before(p.cachedExpiry) {
				token, expiry := p.cachedToken, p.cachedExpiry
				p.mu.Unlock()
				return token, expiry, nil
			}
			p.mu.Unlock()
			select {
			case <-refresh.done:
				if refresh.err == nil {
					return refresh.token, refresh.expiry, nil
				}
				continue
			case <-ctx.Done():
				return "", time.Time{}, ctx.Err()
			}
		}

		refresh := &tokenRefresh{done: make(chan struct{})}
		p.refresh = refresh
		p.mu.Unlock()

		token, err := p.fetchToken(ctx, refresh)

		p.mu.Lock()
		switch {
		case err != nil:
			// Fall back to cached token if it hasn't expired yet
			// Re-evaluate time after refresh attempt, because GetToken may block.
			if fallbackNow := p.now(); p.cachedToken != "" && fallbackNow.Before(p.cachedExpiry) {
				refresh.token, refresh.expiry = p.cachedToken, p.cachedExpiry
				err = nil
			}
		case token.Token == "":
			err = fmt.Errorf("received empty token for scopes %v", p.scopes)
		default:
			p.cachedToken = token.Token
			p.cachedExpiry = token.ExpiresOn
			refresh.token, refresh.expiry = p.cachedToken, p.cachedExpiry
		}
		if err != nil {
			refresh.err = err
		}
		p.refresh = nil
		close(refresh.done)
		p.mu.Unlock()
		return refresh.token, refresh.expiry, refresh.err
	}
}

func (p *TokenProvider) fetchToken(ctx context.Context, refresh *tokenRefresh) (azcore.AccessToken, error) {
	completed := false
	defer func() {
		if completed {
			return
		}
		// Release waiters and clear the in-flight refresh if GetToken panics.
		p.mu.Lock()
		refresh.err = errors.New("token refresh panicked")
		p.refresh = nil
		close(refresh.done)
		p.mu.Unlock()
	}()
	token, err := p.cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: p.scopes})
	completed = true
	return token, err
}
