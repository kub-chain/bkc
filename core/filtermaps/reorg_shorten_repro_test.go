// Regression test for ethereum/go-ethereum#35619 ported to the BKC tree.
// A reorg that shortens the chain onto the block the log-index iterator is
// rendering must not be swapped in while the delimiter flag is set, or the next
// step moves onto head+1 and ChainView.BlockHash panics ("invalid block number").
package filtermaps

import "testing"

func TestLogIteratorUpdateChainViewShortened(t *testing.T) {
	ts := newTestSetup(t)
	ts.chain.addBlocks(10, 2, 1, 1, false)
	const N = uint64(5)
	longView := NewChainView(ts.chain, 6, ts.chain.canonical[6])
	shortView := NewChainView(ts.chain, N, ts.chain.canonical[N])

	// (1) matchViews still accepts the shortened view (pins the real bug) ...
	l := &logIterator{chainView: longView, params: &ts.params, blockNumber: N, delimiter: true}
	if !matchViews(shortView, l.chainView, l.blockNumber) {
		t.Fatal("precondition: matchViews should accept the shortened view")
	}
	// ... but updateChainView must reject it so next() never steps past the head.
	if l.updateChainView(shortView) {
		t.Fatal("updateChainView accepted a shortened view onto the delimiter block (#35619 reintroduced)")
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("next() panicked after a correctly-rejected swap: %v", r)
			}
		}()
		if err := l.next(); err != nil {
			t.Fatalf("next() error: %v", err)
		}
	}()

	// (2) a view that still extends past the iterator is a normal advance: accept.
	l2 := &logIterator{chainView: longView, params: &ts.params, blockNumber: N, delimiter: true}
	if !l2.updateChainView(NewChainView(ts.chain, 8, ts.chain.canonical[8])) {
		t.Fatal("updateChainView wrongly rejected a view extending past the iterator")
	}
	// (3) a finished iterator never steps forward: shortening onto it is safe.
	l3 := &logIterator{chainView: longView, params: &ts.params, blockNumber: N, finished: true}
	if !l3.updateChainView(shortView) {
		t.Fatal("updateChainView wrongly rejected a shortened view for a finished iterator")
	}
}
