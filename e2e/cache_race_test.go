package e2e

import (
	"net/http"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Успешный ответ PUT задерживается уже после записи в PostgreSQL. Пока handler
// ждёт ответ, реальный Redis informer успевает установить последний снимок.
//
//	PUT V1 записан -> ответ ждёт -> spec V2 -> informer GET V2 + ACK
//	             -> ответ V1 доставлен -> следующий worker должен получить V2
//
// Контрольный случай повторно доставляет событие того же V2, пока ждёт ответ V2.
func TestE2E_CacheDelayedStatusPreservesLatestSpec(t *testing.T) {
	cases := []struct {
		name            string
		responseVersion int
	}{
		{name: "delayed-v1", responseVersion: 1},
		{name: "delayed-v2", responseVersion: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shard, client := setupShard(t)
			name := uniqueName("w-cache-response")
			created, err := client.Create(CreateOpts{
				ShardID:    shard,
				Name:       name,
				Spec:       mustJSON(map[string]any{"marker": "v1"}),
				Labels:     map[string]string{"test": "cache-response"},
				Finalizers: []string{operatorFinalizer},
			})
			require.NoError(t, err)
			if tc.responseVersion == 2 {
				cacheUpdateMarker(t, client, created, "v2")
			}

			observer := newCacheStatusObserver(t, client, client.resourcePath(name))
			defer observer.gate.release()
			startOperator(t, operatorOpts{Shard: shard, StorageURL: observer.url, Workers: 1})

			response := cacheAwait(t, observer.committed)
			require.Equal(t, tc.responseVersion, response.Version)
			firstWrite := cacheAwait(t, observer.writes)
			require.Equal(t, tc.responseVersion, firstWrite.Version)

			latest, code, err := client.GetResource(name)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)
			require.Equal(t, tc.responseVersion, latest.CurrentVersion, "the held status response must already be committed")
			rdb := redisClient(t)
			if tc.responseVersion == 1 {
				latest = cacheUpdateMarker(t, client, latest, "v2")
			} else {
				cacheRedeliverUpdate(t, rdb, shard, widgetKind, name)
			}

			read := cacheAwait(t, observer.reads)
			require.Equal(t, latest.Version, read.Version, "informer must read the latest snapshot before the held response is released")
			// ACK/XDEL выполняются после возврата Receive, когда GET уже попал в кэш.
			waitCacheEvents(t, rdb, shard)
			observer.gate.release()
			nextWrite := cacheAwait(t, observer.writes)

			t.Logf("delayed response V%d -> informer GET V%d + ACK -> next worker V%d, marker=%q; state-manager spec V%d",
				response.Version, latest.Version, nextWrite.Version, nextWrite.Status.ObservedMarker, latest.Version)

			// После наблюдения старого worker восстанавливаем доставку для очистки
			// старых версий библиотеки, у которых 409 сам кэш не перечитывает.
			if nextWrite.Version != latest.Version {
				cacheRedeliverUpdate(t, rdb, shard, widgetKind, name)
			}
			_, syncedStatus := waitSynced(t, client, name)
			require.Equal(t, "v2", syncedStatus.ObservedMarker)
			require.Equal(t, latest.Version, nextWrite.Version, "the next worker must use the snapshot already received by the informer")
			require.Equal(t, "v2", nextWrite.Status.ObservedMarker, "the next worker must reconcile the latest spec")
			require.False(t, nextWrite.Status.SameKeyOverlap)
		})
	}
}

func cacheUpdateMarker(t *testing.T, client *SMClient, current *ResourceDTO, marker string) *ResourceDTO {
	t.Helper()
	updated, code, err := client.UpdateResource(current.Name, UpdateBody{
		ShardID:     current.ShardID,
		Spec:        mustJSON(map[string]any{"marker": marker}),
		Labels:      current.Labels,
		Annotations: current.Annotations,
		Finalizers:  current.Finalizers,
		Version:     intPtr(current.Version),
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code)
	return updated
}

func cacheRedeliverUpdate(t *testing.T, rdb *redis.Client, shard, kind, name string) {
	t.Helper()
	xadd(t, rdb, shard, map[string]any{
		"resource_group": widgetGroup,
		"kind":           kind,
		"namespace":      testNamespace,
		"name":           name,
		"type":           "update",
	})
}
