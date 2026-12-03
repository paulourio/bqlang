package catalog

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func writeFakeGcloud(t *testing.T, token string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	marker := filepath.Join(dir, "invoked")
	script := filepath.Join(dir, "gcloud")
	body := "#!/bin/sh\necho 1 >> " + marker + "\necho " + token + "\n"
	require.NoError(t, os.WriteFile(script, []byte(body), 0o700))

	return script, marker
}

func TestDoGETHTTP403DoesNotFallbackToGcloudOrHijackADC(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)

	fakeGcloud, marker := writeFakeGcloud(t, "gcloud-user-tok")

	client := NewRestClient(
		WithBaseURL(srv.URL),
		WithGcloudPath(fakeGcloud),
	)
	client.defaultAuth.mu.Lock()
	client.defaultAuth.scopeStateLocked(bigqueryReadonlyScope).source = oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "adc-readonly-tok",
	})
	client.defaultAuth.mu.Unlock()

	_, err := client.doGET(t.Context(), srv.URL+"/projects/p/datasets/d/tables/t")
	require.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, int32(1), requests.Load(), "HTTP 403 must not retry with gcloud fallback")

	_, statErr := os.Stat(marker)
	require.ErrorIs(t, statErr, os.ErrNotExist, "gcloud must not be spawned on HTTP 403")

	client.defaultAuth.mu.Lock()
	assert.False(t, client.defaultAuth.preferUserGcloud)
	assert.Empty(t, client.defaultAuth.gcloudToken)
	assert.True(t, client.defaultAuth.scopeStateLocked(bigqueryReadonlyScope).retryAt.IsZero())
	client.defaultAuth.mu.Unlock()
}

func TestDoGETHTTP401FallsBackToGcloudOnce(t *testing.T) {
	t.Parallel()

	var authHeaders []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Bearer gcloud-user-tok" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	fakeGcloud, _ := writeFakeGcloud(t, "gcloud-user-tok")

	client := NewRestClient(
		WithBaseURL(srv.URL),
		WithGcloudPath(fakeGcloud),
	)
	client.defaultAuth.mu.Lock()
	client.defaultAuth.scopeStateLocked(bigqueryReadonlyScope).source = oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "expired-adc-tok",
	})
	client.defaultAuth.mu.Unlock()

	body, err := client.doGET(t.Context(), srv.URL+"/projects/p/datasets/d/tables/t")
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true}`, string(body))
	assert.Equal(t, []string{"Bearer expired-adc-tok", "Bearer gcloud-user-tok"}, authHeaders)
}

func TestCachedOrSkipADCGatesGcloudTokenPerScope(t *testing.T) {
	t.Parallel()

	now := time.Now()
	d := &defaultTokenCache{
		gcloudToken:      "gcloud-fallback-tok",
		gcloudExp:        now.Add(5 * time.Minute),
		preferUserGcloud: true,
		adcByScope: map[string]*adcScopeState{
			bigqueryScope: {
				retryAt: now.Add(5 * time.Minute),
			},
			bigqueryReadonlyScope: {
				source: oauth2.StaticTokenSource(&oauth2.Token{
					AccessToken: "adc-readonly-tok",
				}),
			},
		},
	}

	// Scope with active retryAt gets the cached gcloud token and skips ADC.
	tok, skipADC, hit := d.cachedOrSkipADC(now, bigqueryScope)
	assert.True(t, hit)
	assert.True(t, skipADC)
	assert.Equal(t, "gcloud-fallback-tok", tok)

	// Unrelated scope whose ADC has NOT failed must NOT be hijacked by gcloudToken.
	tok, skipADC, hit = d.cachedOrSkipADC(now, bigqueryReadonlyScope)
	assert.False(t, hit)
	assert.False(t, skipADC)
	assert.Empty(t, tok)

	// TokenForScopes on the healthy scope returns its ADC token, while the
	// backed-off scope returns the cached gcloud token.
	readonlyTok, err := d.TokenForScopes(t.Context(), bigqueryReadonlyScope)
	require.NoError(t, err)
	assert.Equal(t, "adc-readonly-tok", readonlyTok)

	fullTok, err := d.TokenForScopes(t.Context(), bigqueryScope)
	require.NoError(t, err)
	assert.Equal(t, "gcloud-fallback-tok", fullTok)
}
