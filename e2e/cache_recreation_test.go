package e2e

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// Ответ PUT для A задержан после записи в БД. Пока handler ждёт ответ, A удаляется,
// а informer получает B под тем же именем. У B версия снова начинается с 1.
//
//	PUT A/v2 -> задержанный 200 -> delete A -> create B/v1 -> cache B -> ответ A
//	следующий worker должен получить B/v1, даже когда версия ответа A выше.
func TestE2E_CacheDelayedStatusPreservesRecreatedResource(t *testing.T) {
	shard, client := setupShard(t)
	rdb := redisClient(t)
	name := uniqueName("cache-recreated")
	path := client.kindResourcePath(gadgetKind, name)

	_, err := client.Create(CreateOpts{
		Kind:    gadgetKind,
		ShardID: shard,
		Name:    name,
		Spec:    mustJSON(map[string]any{"marker": "A"}),
	})
	require.NoError(t, err)
	code, _, err := client.Do(http.MethodPut, path, UpdateBody{
		ShardID: shard,
		Spec:    mustJSON(map[string]any{"marker": "A"}),
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code)

	observer := newCacheStatusObserver(t, client, path)
	startOperator(t, operatorOpts{Shard: shard, Workers: 1, StorageURL: observer.url})
	t.Cleanup(observer.gate.release)

	first := cacheAwait(t, observer.writes)
	require.Equal(t, 2, first.Version)
	committed := cacheAwait(t, observer.committed)
	require.Equal(t, 2, committed.Version)

	code, _, err = client.Do(http.MethodDelete, path, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, code)
	waitCacheEvents(t, rdb, shard)

	replacement, err := client.Create(CreateOpts{
		Kind:    gadgetKind,
		ShardID: shard,
		Name:    name,
		Spec:    mustJSON(map[string]any{"marker": "B"}),
	})
	require.NoError(t, err)
	require.Equal(t, 1, replacement.Version)

	cached := cacheAwait(t, observer.reads)
	require.Equal(t, 1, cached.Version)
	require.Equal(t, "B", cached.Spec.Marker)
	waitCacheEvents(t, rdb, shard)

	observer.gate.release()
	next := cacheAwait(t, observer.writes)

	stored, code, err := client.GetKind(gadgetKind, name)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code)
	t.Logf(
		"delayed response A/v%d; informer received B/v%d; next worker version=%d marker=%s; state-manager version=%d",
		committed.Version,
		cached.Version,
		next.Version,
		next.Status.ObservedMarker,
		stored.Version,
	)
	require.Equal(t, 1, stored.Version)
	require.JSONEq(t, `{"marker":"B"}`, string(stored.Spec))

	// Старый runtime после наблюдения A получает настоящее событие B, чтобы
	// завершение теста не зависело от его бесконечных повторов с устаревшей A.
	if next.Version != replacement.Version || next.Status.ObservedMarker != "B" {
		cacheRedeliverUpdate(t, rdb, shard, gadgetKind, name)
		waitCacheEvents(t, rdb, shard)
	}

	require.Equal(t, 1, next.Version, "next worker must receive replacement B")
	require.Equal(t, "B", next.Status.ObservedMarker, "next worker must reconcile B's spec")
}
