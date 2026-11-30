package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Через прокси ходит только оператор. Тестовый клиент читает и меняет ресурс напрямую.
func newCacheProxy(t *testing.T, cl *SMClient, before func(*http.Request) error, after func(*http.Response) error) string {
	t.Helper()

	proxy := httputil.NewSingleHostReverseProxy(cl.base)
	proxy.ModifyResponse = after
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if before != nil {
			if err := before(r); err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// Эти поля одинаково представлены в запросах оператора и ответах state-manager.
type cacheSnapshot struct {
	Name    string       `json:"name"`
	Version int          `json:"version"`
	Status  widgetStatus `json:"status"`
	Spec    struct {
		Marker string `json:"marker"`
	} `json:"spec"`
}

// После наблюдения тело должно дойти до state-manager или оператора без изменений.
func cacheJSON(body *io.ReadCloser, dst any) error {
	original := *body
	defer original.Close()

	data, err := io.ReadAll(original)
	if err != nil {
		return err
	}
	*body = io.NopCloser(bytes.NewReader(data))
	return json.Unmarshal(data, dst)
}

type cacheGate struct {
	done chan struct{}
	once sync.Once
}

func newCacheGate() *cacheGate {
	return &cacheGate{done: make(chan struct{})}
}

func (g *cacheGate) wait(ctx context.Context) error {
	select {
	case <-g.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *cacheGate) release() {
	g.once.Do(func() { close(g.done) })
}

func cacheAwait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case result := <-ch:
		return result
	case <-time.After(readyTimeout):
		t.Fatal("timed out waiting for the operator HTTP request or response")
		var zero T
		return zero
	}
}

// Вызывается после успешной записи в state-manager. В выделенном шарде событие
// исчезает из стрима только после того, как Receive обработал его и вызвал ACK.
func waitCacheEvents(t *testing.T, rdb *redis.Client, shard string) {
	t.Helper()

	require.NoError(t, waitUntil(readyTimeout, pollStep, func() (bool, error) {
		count, err := rdb.XLen(t.Context(), streamName(shard)).Result()
		return count == 0, err
	}), "informer did not finish processing the event for shard %s", shard)
}

// Наблюдаем два соседних прохода одного worker и первый GET между ними.
// Ответ первого успешного PUT уже записан в БД, но ещё не передан оператору.
type cacheStatusObserver struct {
	url       string
	committed chan cacheSnapshot
	writes    chan cacheSnapshot
	reads     chan cacheSnapshot
	gate      *cacheGate
}

func newCacheStatusObserver(t *testing.T, client *SMClient, path string) *cacheStatusObserver {
	t.Helper()

	observer := &cacheStatusObserver{
		committed: make(chan cacheSnapshot, 1),
		writes:    make(chan cacheSnapshot, 2),
		reads:     make(chan cacheSnapshot, 1),
		gate:      newCacheGate(),
	}
	var writes atomic.Int32
	var held atomic.Bool
	var read atomic.Bool
	observer.url = newCacheProxy(t, client, func(request *http.Request) error {
		if request.Method != http.MethodPut || request.URL.Path != path+"/status" || writes.Add(1) > 2 {
			return nil
		}
		var snapshot cacheSnapshot
		if err := cacheJSON(&request.Body, &snapshot); err != nil {
			return err
		}
		observer.writes <- snapshot
		return nil
	}, func(response *http.Response) error {
		request := response.Request
		if response.StatusCode != http.StatusOK {
			return nil
		}
		if request.Method == http.MethodGet && request.URL.Path == path && read.CompareAndSwap(false, true) {
			var snapshot cacheSnapshot
			if err := cacheJSON(&response.Body, &snapshot); err != nil {
				return err
			}
			observer.reads <- snapshot
		}
		if request.Method != http.MethodPut || request.URL.Path != path+"/status" || !held.CompareAndSwap(false, true) {
			return nil
		}
		var snapshot cacheSnapshot
		if err := cacheJSON(&response.Body, &snapshot); err != nil {
			return err
		}
		observer.committed <- snapshot
		return observer.gate.wait(request.Context())
	})
	return observer
}
