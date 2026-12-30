package wire

import (
	"runtime"
	"sort"
	"sync/atomic"
	"testing"
	"time"
)

func sortStrings(s []string) { sort.Strings(s) }

// crossCore measures one page per iteration: this thread encodes page k into a
// shared buffer, and a thread spinning on another core decodes and acknowledges
// it. Go cannot pin threads on macOS, so the two may share a core.
func crossCore(b *testing.B, pages int, enc func(dst []byte, k int) int, dec func(src []byte, k int)) {
	buf := make([]byte, 1<<20)
	var seq, ack, page, size, stop uint64
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		for k := uint64(1); ; k++ {
			for atomic.LoadUint64(&seq) < k {
				if atomic.LoadUint64(&stop) != 0 {
					return
				}
			}
			dec(buf, int(atomic.LoadUint64(&page)))
			atomic.StoreUint64(&ack, k)
		}
	}()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	k := 0
	b.ResetTimer()
	t0 := time.Now()
	for i := 1; i <= b.N; i++ {
		size += uint64(enc(buf, k))
		atomic.StoreUint64(&page, uint64(k))
		atomic.StoreUint64(&seq, uint64(i))
		for atomic.LoadUint64(&ack) < uint64(i) {
		}
		if k++; k == pages {
			k = 0
		}
	}
	elapsed := time.Since(t0)
	b.StopTimer()
	atomic.StoreUint64(&stop, 1)
	<-done
	b.ReportMetric(float64(size)/float64(b.N), "B/page")
	b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N)/200, "ns/rec")
}
