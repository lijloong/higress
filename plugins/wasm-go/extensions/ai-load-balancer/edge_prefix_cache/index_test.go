package edge_prefix_cache

import "testing"

func chain(seeds ...byte) [][]byte {
	digests := make([][]byte, 0, len(seeds))
	for _, seed := range seeds {
		raw := make([]byte, digestSize)
		for i := range raw {
			raw[i] = seed + byte(i)
		}
		digests = append(digests, raw)
	}
	return digests
}

func TestMatchedStopsAtFirstMiss(t *testing.T) {
	index := newPrefixIndex(16)
	digests := chain(1, 2, 3, 4)
	if got := index.matched("dp-a", "qwen", 4, digests); got != 0 {
		t.Fatalf("expected 0 on an empty index, got %d", got)
	}

	index.confirm("dp-a", "qwen", 4, digests, 3, 100)
	if got := index.matched("dp-a", "qwen", 4, digests); got != 3 {
		t.Fatalf("expected 3 confirmed blocks, got %d", got)
	}

	// A hole at the head must invalidate the whole prediction, even though
	// deeper blocks are still indexed.
	if removed := index.truncate("dp-a", "qwen", 4, digests, 0, 1, 200); removed != 1 {
		t.Fatalf("expected 1 removed entry, got %d", removed)
	}
	if got := index.matched("dp-a", "qwen", 4, digests); got != 0 {
		t.Fatalf("expected 0 after a head hole, got %d", got)
	}
}

func TestNamespacesAreIsolated(t *testing.T) {
	index := newPrefixIndex(16)
	digests := chain(1, 2, 3)
	index.confirm("dp-a", "qwen", 4, digests, 3, 100)

	if got := index.matched("dp-a", "qwen", 8, digests); got != 0 {
		t.Fatalf("block size must isolate namespaces, got %d", got)
	}
	if got := index.matched("dp-a", "other-model", 4, digests); got != 0 {
		t.Fatalf("model must isolate namespaces, got %d", got)
	}
	if got := index.matched("dp-b", "qwen", 4, digests); got != 0 {
		t.Fatalf("DPs must not share entries, got %d", got)
	}
}

func TestTruncateKeepsNewerConfirmations(t *testing.T) {
	index := newPrefixIndex(16)
	digests := chain(1, 2, 3)
	index.confirm("dp-a", "qwen", 4, digests, 2, 100)

	// A concurrent request confirmed the third block after this request started.
	index.confirm("dp-a", "qwen", 4, digests[2:], 1, 500)
	if removed := index.truncate("dp-a", "qwen", 4, digests, 1, 3, 200); removed != 1 {
		t.Fatalf("expected only the stale entry to be removed, got %d", removed)
	}
	if got := index.matched("dp-a", "qwen", 4, digests); got != 1 {
		t.Fatalf("expected the newer confirmation to survive, got %d", got)
	}
}

func TestEvictionKeepsMostRecent(t *testing.T) {
	index := newPrefixIndex(2)
	digests := chain(1, 2, 3)
	index.confirm("dp-a", "qwen", 4, digests, 3, 100)

	if got := index.size("dp-a"); got != 2 {
		t.Fatalf("expected the index to be capped at 2, got %d", got)
	}
	if got := index.matched("dp-a", "qwen", 4, digests); got != 0 {
		t.Fatalf("evicting the head must break the chain, got %d", got)
	}
}

func TestConfirmRefreshesWithoutGrowing(t *testing.T) {
	index := newPrefixIndex(2)
	digests := chain(1, 2, 3)
	index.confirm("dp-a", "qwen", 4, digests, 2, 100)
	index.confirm("dp-a", "qwen", 4, digests, 2, 200)
	if got := index.size("dp-a"); got != 2 {
		t.Fatalf("expected 2 entries after a refresh, got %d", got)
	}
	if got := index.matched("dp-a", "qwen", 4, digests); got != 2 {
		t.Fatalf("expected 2 matched blocks, got %d", got)
	}
}

func TestObservedTracksNamespace(t *testing.T) {
	index := newPrefixIndex(16)
	digests := chain(1, 2)
	if index.observed("dp-a", "qwen", 4) {
		t.Fatalf("expected an unobserved namespace")
	}
	index.confirm("dp-a", "qwen", 4, digests, 2, 100)
	if !index.observed("dp-a", "qwen", 4) {
		t.Fatalf("expected the namespace to be observed after feedback")
	}
	index.truncate("dp-a", "qwen", 4, digests, 0, 2, 200)
	if index.observed("dp-a", "qwen", 4) {
		t.Fatalf("expected the namespace to be unobserved again")
	}
}
