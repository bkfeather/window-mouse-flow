//go:build windows

package kvm

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestClipWorkerSerializesAndCoalesces verifies that clipboard handoffs never
// run concurrently and that rapid screen switches during an in-flight handoff
// collapse into the latest direction only.
func TestClipWorkerSerializesAndCoalesces(t *testing.T) {
	var mu sync.Mutex
	var ran []clipTask
	var active, maxActive int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})

	w := newClipWorker(func(task clipTask) {
		cur := atomic.AddInt32(&active, 1)
		for {
			old := atomic.LoadInt32(&maxActive)
			if cur <= old || atomic.CompareAndSwapInt32(&maxActive, old, cur) {
				break
			}
		}
		mu.Lock()
		ran = append(ran, task)
		first := len(ran) == 1
		mu.Unlock()
		if first {
			close(firstStarted)
			<-releaseFirst
		}
		atomic.AddInt32(&active, -1)
	})
	defer w.close()

	w.submit(clipTaskPushToClient)
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first clipboard task did not start")
	}

	// 第一次切屏任务还在执行时连续来回切屏：中间方向应被合并，只保留最新一次。
	w.submit(clipTaskRequestClient)
	w.submit(clipTaskPushToClient)
	w.submit(clipTaskRequestClient)
	close(releaseFirst)

	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(ran) == 2
	}, "latest pending clipboard task runs after the first one")

	// 留一点时间确认不会额外补跑被合并掉的旧任务。
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	got := append([]clipTask(nil), ran...)
	mu.Unlock()
	if len(got) != 2 || got[0] != clipTaskPushToClient || got[1] != clipTaskRequestClient {
		t.Fatalf("executed clipboard tasks = %v, want [push request]", got)
	}
	if m := atomic.LoadInt32(&maxActive); m != 1 {
		t.Fatalf("max concurrent clipboard tasks = %d, want 1", m)
	}
}
