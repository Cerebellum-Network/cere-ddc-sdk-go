package indexer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewRequiresHTTPS(t *testing.T) {
	_, err := New("http://indexer.invalid")
	require.ErrorIs(t, err, ErrNotConfigured)

	_, err = New("http://indexer.invalid", WithInsecureHTTP())
	require.NoError(t, err)

	_, err = New("https://indexer.invalid")
	require.NoError(t, err)

	_, err = New("HTTPS://indexer.invalid")
	require.NoError(t, err)

	for _, noHost := range []string{"https://", "https:///v1", "https://:443", "indexer.invalid"} {
		_, err = New(noHost)
		require.ErrorIs(t, err, ErrNotConfigured, noHost)
	}

	_, err = New("ftp://indexer.invalid", WithInsecureHTTP())
	require.ErrorIs(t, err, ErrNotConfigured)
}

// An https index that redirects to http is followed only with WithInsecureHTTP,
// and the caller's own HTTP client is left as it was.
func TestRedirectToHTTP(t *testing.T) {
	var plainCalls atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer secure.Close()

	httpClient := secure.Client()
	client, err := New(secure.URL, WithHTTPClient(httpClient))
	require.NoError(t, err)
	_, err = client.LookupBucket(context.Background(), 1)
	require.ErrorIs(t, err, ErrUnavailable)
	require.Zero(t, plainCalls.Load())
	require.Nil(t, httpClient.CheckRedirect)

	client, err = New(secure.URL, WithHTTPClient(httpClient), WithInsecureHTTP())
	require.NoError(t, err)
	_, err = client.LookupBucket(context.Background(), 1)
	require.Error(t, err)
	require.Positive(t, plainCalls.Load())
}

// Redirects between https URLs still work and still stop at a limit.
func TestRedirectHTTPSLoopStops(t *testing.T) {
	var calls atomic.Int32
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer secure.Close()

	client, err := New(secure.URL, WithHTTPClient(secure.Client()))
	require.NoError(t, err)
	_, err = client.LookupBucket(context.Background(), 1)
	require.ErrorIs(t, err, ErrUnavailable)
	require.True(t, strings.Contains(err.Error(), "redirects"), err.Error())
	require.Greater(t, calls.Load(), int32(1))
}
