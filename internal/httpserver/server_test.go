package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHealthz_OkWhenDockerCheckSucceeds(t *testing.T) {
	mux := newMux(okHandler(), nil, nil, "secret", func(context.Context) error { return nil })

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestHealthz_UnavailableWhenDockerCheckFails(t *testing.T) {
	mux := newMux(okHandler(), nil, nil, "secret", func(context.Context) error { return errors.New("daemon down") })

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestHealthz_DoesNotRequireAuth(t *testing.T) {
	mux := newMux(okHandler(), nil, nil, "secret", func(context.Context) error { return nil })

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil) // no Authorization header
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestMCPEndpoint_RequiresAuth(t *testing.T) {
	mux := newMux(okHandler(), nil, nil, "secret", func(context.Context) error { return nil })

	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestFileDownloadEndpoint_RequiresAuth(t *testing.T) {
	mux := newMux(okHandler(), nil, okHandler(), "secret", func(context.Context) error { return nil })

	req := httptest.NewRequest(http.MethodGet, "/files/some-id", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	req = httptest.NewRequest(http.MethodGet, "/files/some-id", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestFileDownloadEndpoint_NotRegisteredWhenHandlerIsNil(t *testing.T) {
	mux := newMux(okHandler(), nil, nil, "secret", func(context.Context) error { return nil })

	req := httptest.NewRequest(http.MethodGet, "/files/some-id", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}
