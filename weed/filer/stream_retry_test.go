package filer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

func TestChunkFetchRetriesSingleVolume(t *testing.T) {
	util_http.InitGlobalHttpClient()
	for _, failure := range []string{"short", "truncated", "server error"} {
		t.Run(failure, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					switch failure {
					case "server error":
						http.Error(w, "temporary failure", http.StatusServiceUnavailable)
					case "truncated":
						w.Header().Set("Content-Length", "10")
						_, _ = io.WriteString(w, "012")
					default:
						_, _ = io.WriteString(w, "012")
					}
					return
				}
				w.Header().Set("Range", r.Header.Get("Range"))
				_, _ = io.WriteString(w, "0123456789")
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			var output bytes.Buffer
			n, err := retriedStreamFetchChunkData(ctx, &output, []string{srv.URL}, "", nil, false, true, 0, 10, nil)
			if err != nil || n != 10 || attempts.Load() != 2 {
				t.Fatalf("written=%d attempts=%d err=%v", n, attempts.Load(), err)
			}
			if output.String() != "0123456789" {
				t.Fatalf("duplicate or failed-attempt bytes: %q", output.String())
			}
		})
	}
}

func TestChunkFetchCancellationDuringBackoff(t *testing.T) {
	util_http.InitGlobalHttpClient()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		http.Error(w, "temporary", http.StatusServiceUnavailable)
		cancel()
	}))
	defer srv.Close()
	_, err := retriedStreamFetchChunkData(ctx, io.Discard, []string{srv.URL}, "", nil, false, true, 0, 10, nil)
	if !errors.Is(err, context.Canceled) || attempts.Load() != 1 {
		t.Fatalf("attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestChunkFetchDestinationFailureDoesNotRetry(t *testing.T) {
	util_http.InitGlobalHttpClient()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		_, _ = io.WriteString(w, "0123456789")
	}))
	defer srv.Close()
	_, err := retriedStreamFetchChunkData(t.Context(), &failOnWrite{}, []string{srv.URL}, "", nil, false, true, 0, 10, nil)
	if !isChunkWriteError(err) || attempts.Load() != 1 {
		t.Fatalf("attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestChunkFetchRetriesReplicaBeforeBackoff(t *testing.T) {
	util_http.InitGlobalHttpClient()
	var first, second atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Add(1)
		_, _ = io.WriteString(w, "012")
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		_, _ = io.WriteString(w, "0123456789")
	}))
	defer good.Close()
	var output bytes.Buffer
	n, err := retriedStreamFetchChunkData(t.Context(), &output, []string{bad.URL, good.URL}, "", nil, false, true, 0, 10, nil)
	if err != nil || n != 10 || output.String() != "0123456789" || first.Load() != 1 || second.Load() != 1 {
		t.Fatalf("written=%d body=%q requests=%d/%d err=%v", n, output.String(), first.Load(), second.Load(), err)
	}
}

func TestChunkFetchDoesNotRetryPublishedPrefix(t *testing.T) {
	util_http.InitGlobalHttpClient()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		if attempts.Add(1) == 1 {
			_, _ = io.WriteString(w, "BAD")
		} else {
			_, _ = io.WriteString(w, "0123456789")
		}
	}))
	defer srv.Close()
	var out bytes.Buffer
	writer := struct{ io.Writer }{&out}
	n, err := retriedStreamFetchChunkData(t.Context(), writer, []string{srv.URL}, "", nil, false, true, 0, 10, nil)
	if err == nil || n != 3 || out.String() != "BAD" || attempts.Load() != 1 {
		t.Fatalf("written=%d body=%q attempts=%d err=%v", n, out.String(), attempts.Load(), err)
	}
}
