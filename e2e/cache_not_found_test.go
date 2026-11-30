package e2e

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Родитель ждёт GET отсутствующего ребёнка. После появления ребёнка informer
// кладёт его в кэш, а старый ответ 404 приходит уже после ACK события create.
//
//	GET child -> 404 ждёт -> create child -> informer GET 200 + ACK -> старый 404
//	локальный кэш уже знает ребёнка, поэтому повторный POST ему не требуется.
func TestE2E_CacheLateNotFoundPreservesCreatedChild(t *testing.T) {
	shard, client := setupShard(t)
	rdb := redisClient(t)
	parentName := uniqueName("cache-parent")
	childName := uniqueName("cache-child")
	parentPath := client.resourcePath(parentName)
	childPath := client.resourcePath(childName)

	_, err := client.Create(CreateOpts{
		ShardID:    shard,
		Name:       parentName,
		Spec:       mustJSON(map[string]any{"children": []string{childName}}),
		Finalizers: []string{operatorFinalizer},
	})
	require.NoError(t, err)

	gate := newCacheGate()
	notFound := make(chan struct{}, 1)
	childRead := make(chan cacheSnapshot, 1)
	parentSaved := make(chan struct{}, 1)
	var held atomic.Bool
	var read atomic.Bool
	var saved atomic.Bool
	var duplicateCreates atomic.Int32
	var duplicateStatus atomic.Int32
	proxyURL := newCacheProxy(t, client, func(request *http.Request) error {
		if request.Method != http.MethodPost || request.URL.Path != client.createPath() {
			return nil
		}
		var snapshot cacheSnapshot
		if err := cacheJSON(&request.Body, &snapshot); err != nil {
			return err
		}
		if snapshot.Name == childName {
			duplicateCreates.Add(1)
		}
		return nil
	}, func(response *http.Response) error {
		request := response.Request
		if request.Method == http.MethodGet && request.URL.Path == childPath {
			if response.StatusCode == http.StatusNotFound && held.CompareAndSwap(false, true) {
				notFound <- struct{}{}
				return gate.wait(request.Context())
			}
			if response.StatusCode == http.StatusOK && read.CompareAndSwap(false, true) {
				var snapshot cacheSnapshot
				if err := cacheJSON(&response.Body, &snapshot); err != nil {
					return err
				}
				childRead <- snapshot
			}
		}
		if request.Method == http.MethodPost && request.URL.Path == client.createPath() {
			duplicateStatus.Store(int32(response.StatusCode))
		}
		if request.Method == http.MethodPut &&
			request.URL.Path == parentPath+"/status" &&
			response.StatusCode == http.StatusOK && saved.CompareAndSwap(false, true) {
			parentSaved <- struct{}{}
		}
		return nil
	})
	startOperator(t, operatorOpts{Shard: shard, Workers: 1, StorageURL: proxyURL})
	t.Cleanup(gate.release)
	cacheAwait(t, notFound)

	child, err := client.Create(CreateOpts{
		ShardID:    shard,
		Name:       childName,
		Spec:       mustJSON(map[string]any{"marker": "created-directly"}),
		Labels:     map[string]string{"e2e-parent": parentName},
		Finalizers: []string{operatorFinalizer},
	})
	require.NoError(t, err)
	cachedChild := cacheAwait(t, childRead)
	require.Equal(t, childName, cachedChild.Name)
	require.Equal(t, child.Version, cachedChild.Version)
	waitCacheEvents(t, rdb, shard)

	gate.release()
	cacheAwait(t, parentSaved)
	waitSynced(t, client, childName)
	waitSynced(t, client, parentName)

	t.Logf("delayed GET child 404 -> informer GET child V%d + ACK -> parent resumes; duplicate POST attempts=%d, status=%d",
		cachedChild.Version, duplicateCreates.Load(), duplicateStatus.Load())
	require.Zero(t, duplicateCreates.Load(), "parent must use the child already received by the informer")
}
