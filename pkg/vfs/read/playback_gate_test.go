package read

import (
	"testing"
)

// A playback read reaches the FUSE boundary as a burst of adjacent page-sized
// reads. With the durable cache disabled the window path fetches one merged
// window for the burst; the exact-seek path must not turn that burst into many
// small backend round trips or a larger window than the baseline.
func TestDirectRangePlaybackBurstGate(t *testing.T) {
	const page = int64(16 << 10)
	const reads = 32 // one 512 KiB player read split by the kernel
	offset := int64(ChunkSize) + 1000
	burst := page * reads

	driven := func(exact bool) (calls []stagedCall) {
		var r *stagedReader
		if exact {
			r = newExactStagedReader(t, 16<<20)
		} else {
			r = newStagedReader(t, 16<<20)
		}
		for i := int64(0); i < reads; i++ {
			r.read(t, sessionContext(1, uint64(i+1)), offset+i*page, page)
		}
		return r.host.recorded()
	}

	summarize := func(calls []stagedCall) (foreground int, bytes int64) {
		for _, call := range calls {
			if call.Prefetch {
				continue
			}
			foreground++
			bytes += call.Size
		}
		return foreground, bytes
	}

	baseCalls := driven(false)
	baseCount, baseBytes := summarize(baseCalls)
	exactCount, exactBytes := summarize(driven(true))

	t.Logf("burst bytes=%d baseline calls=%d bytes=%d; exact calls=%d bytes=%d",
		burst, baseCount, baseBytes, exactCount, exactBytes)
	if testing.Verbose() {
		for _, c := range driven(true) {
			t.Logf("exact range offset=%d size=%d prefetch=%v", c.Offset, c.Size, c.Prefetch)
		}
	}

	if exactCount > baseCount+1 {
		t.Fatalf("playback burst issued %d foreground ranges, baseline %d: exact seek must fall back after the seed", exactCount, baseCount)
	}
	if exactBytes > baseBytes*11/10 {
		t.Fatalf("playback burst fetched %d bytes, baseline %d: exact seek must not inflate the burst window", exactBytes, baseBytes)
	}
}

// A playback session that seeks repeatedly must stop paying the extra seed
// request after its first observed burst: the window path then fetches one
// merged range per seek, while the exact path would add a seed round trip.
func TestDirectRangePlaybackRepeatedSeeksStayOnWindowPath(t *testing.T) {
	const page = int64(16 << 10)
	const reads = 32

	r := newExactStagedReader(t, 16<<20)
	burst := func(offset int64, requestBase uint64) {
		for i := int64(0); i < reads; i++ {
			r.read(t, sessionContext(1, requestBase+uint64(i)), offset+i*page, page)
		}
	}

	burst(int64(ChunkSize)+1000, 1)
	firstCount, firstBytes := countForeground(r.host.recorded())
	if firstCount > 3 {
		t.Fatalf("first seek burst issued %d foreground ranges, want a seed and one fallback window", firstCount)
	}

	burst(3*int64(ChunkSize)+1000, 1000)
	allCount, allBytes := countForeground(r.host.recorded())
	secondCount := allCount - firstCount
	secondBytes := allBytes - firstBytes
	t.Logf("first burst calls=%d bytes=%d; second burst calls=%d bytes=%d", firstCount, firstBytes, secondCount, secondBytes)

	if secondCount != 1 {
		t.Fatalf("second seek burst issued %d foreground ranges, want 1 window request: a seek-heavy session must not pay the seed again", secondCount)
	}
	if secondBytes > 2*ChunkSize {
		t.Fatalf("second seek burst fetched %d bytes, want at most one merged two-chunk window (%d)", secondBytes, 2*ChunkSize)
	}
}

func countForeground(calls []stagedCall) (int, int64) {
	var foreground int
	var bytes int64
	for _, call := range calls {
		if call.Prefetch {
			continue
		}
		foreground++
		bytes += call.Size
	}
	return foreground, bytes
}
