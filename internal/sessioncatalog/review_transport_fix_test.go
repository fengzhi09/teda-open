package sessioncatalog

import (
	"sync"
	"testing"
	"time"
)

// floodConn 一次性灌入远超投递队列容量的帧，验证读取协程不会静默丢帧。
type floodConn struct{ lines chan []byte }

func (f *floodConn) Send([]byte) error    { return nil }
func (f *floodConn) Lines() <-chan []byte { return f.lines }
func (f *floodConn) Close() error         { return nil }

func TestReviewMcodeCloseIsIdempotent(t *testing.T) {
	conn, err := dialAppProcess([]string{"sh", "-c", "cat"})
	if err != nil {
		t.Skipf("无法启动测试子进程：%v", err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); errs[i] = conn.Close() }(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("并发 Close 死锁或二次 Wait 阻塞")
	}
	if errs[0] != errs[1] {
		t.Fatalf("重复 Close 必须返回同一次 Wait 结果：%v / %v", errs[0], errs[1])
	}
}
