package e2e

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Informer уже прочитал V2, но его ответ задержан перед установкой в кэш.
// После настоящего 409 worker должен сам перечитать ресурс до нового прохода.
//
//	worker V1 -> PUT ждёт -> spec V2 -> informer GET V2 ждёт
//	          -> PUT получает 409 -> прямой GET V2 -> следующий worker V2
//
// При отказе первого прямого GET бизнес-обработка ждёт успешного перечитывания.
func TestE2E_CacheConflictRefreshesBeforeNextWorker(t *testing.T) {
	cases := []struct {
		name             string
		failFirstRefresh bool
	}{
		{name: "successful-refresh"},
		{name: "first-refresh-fails", failFirstRefresh: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shard, client := setupShard(t)
			rdb := redisClient(t)
			name := uniqueName("w-cache-conflict")
			created, err := client.Create(CreateOpts{
				ShardID:    shard,
				Name:       name,
				Spec:       mustJSON(map[string]any{"marker": "v1"}),
				Labels:     map[string]string{"test": "cache-conflict"},
				Finalizers: []string{operatorFinalizer},
			})
			require.NoError(t, err)

			path := client.resourcePath(name)
			firstWrite := newCacheGate()
			informerReply := newCacheGate()
			secondWrite := newCacheGate()
			defer firstWrite.release()
			defer informerReply.release()
			defer secondWrite.release()

			writes := make(chan cacheSnapshot, 2)
			informerRead := make(chan cacheSnapshot, 1)
			conflicts := make(chan struct{}, 1)
			var writeCount atomic.Int32
			var refreshCount atomic.Int32
			var successfulRefreshes atomic.Int32
			var heldInformer atomic.Bool
			var conflictSeen atomic.Bool
			proxyURL := newCacheProxy(t, client, func(request *http.Request) error {
				if request.Method == http.MethodGet && request.URL.Path == path && conflictSeen.Load() {
					if refreshCount.Add(1) == 1 && tc.failFirstRefresh {
						return errors.New("injected failure of conflict refresh")
					}
				}
				if request.Method != http.MethodPut || request.URL.Path != path+"/status" {
					return nil
				}

				pass := writeCount.Add(1)
				if pass > 2 {
					return nil
				}
				var snapshot cacheSnapshot
				if err := cacheJSON(&request.Body, &snapshot); err != nil {
					return err
				}
				writes <- snapshot
				if pass == 1 {
					return firstWrite.wait(request.Context())
				}
				return secondWrite.wait(request.Context())
			}, func(response *http.Response) error {
				request := response.Request
				if request.Method == http.MethodPut && request.URL.Path == path+"/status" && response.StatusCode == http.StatusConflict {
					if conflictSeen.CompareAndSwap(false, true) {
						conflicts <- struct{}{}
					}
				}
				if request.Method != http.MethodGet || request.URL.Path != path || response.StatusCode != http.StatusOK {
					return nil
				}

				if heldInformer.CompareAndSwap(false, true) {
					var snapshot cacheSnapshot
					if err := cacheJSON(&response.Body, &snapshot); err != nil {
						return err
					}
					informerRead <- snapshot
					return informerReply.wait(request.Context())
				}
				if conflictSeen.Load() {
					successfulRefreshes.Add(1)
				}
				return nil
			})
			startOperator(t, operatorOpts{Shard: shard, StorageURL: proxyURL, Workers: 1})

			first := cacheAwait(t, writes)
			require.Equal(t, 1, first.Version)
			latest := cacheUpdateMarker(t, client, created, "v2")
			pending := cacheAwait(t, informerRead)
			require.Equal(t, latest.Version, pending.Version)

			firstWrite.release()
			cacheAwait(t, conflicts)
			next := cacheAwait(t, writes)
			readsBeforeWorker := refreshCount.Load()
			successfulReadsBeforeWorker := successfulRefreshes.Load()
			t.Logf("PUT V1 -> real 409; informer V%d reply held; refresh GETs=%d, successful=%d; next worker V%d marker=%q",
				pending.Version, readsBeforeWorker, successfulReadsBeforeWorker, next.Version, next.Status.ObservedMarker)

			// Старая библиотека восстанавливается после доставки удержанного события.
			// Это завершает оператор и сохраняет диагностический снимок второго worker.
			informerReply.release()
			waitCacheEvents(t, rdb, shard)
			secondWrite.release()
			_, syncedStatus := waitSynced(t, client, name)
			require.Equal(t, "v2", syncedStatus.ObservedMarker)

			require.Equal(t, latest.Version, next.Version, "the conflict must refresh the cache before the next business pass")
			require.Equal(t, "v2", next.Status.ObservedMarker)
			require.GreaterOrEqual(t, successfulReadsBeforeWorker, int32(1), "a successful direct GET must precede the next worker")
			if tc.failFirstRefresh {
				require.GreaterOrEqual(t, readsBeforeWorker, int32(2), "failed refresh must be retried before business logic")
			}
		})
	}
}
