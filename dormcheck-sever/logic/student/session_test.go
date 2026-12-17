package student

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestLockStudentSessionSerializesAndReleases(t *testing.T) {
	unlock := LockStudentSession("20240002")
	acquired := make(chan struct{})
	go func() {
		unlockSecond := LockStudentSession("20240002")
		close(acquired)
		unlockSecond()
	}()

	select {
	case <-acquired:
		t.Fatal("second caller acquired the same student's lock before release")
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("second caller did not acquire the lock after release")
	}
}

func TestLockStudentSessionAllowsDifferentStudentsInParallel(t *testing.T) {
	var active int32
	var maxActive int32
	done := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		stuID := "2024000" + string(rune('3'+i))
		go func() {
			unlock := LockStudentSession(stuID)
			current := atomic.AddInt32(&active, 1)
			for {
				previous := atomic.LoadInt32(&maxActive)
				if current <= previous || atomic.CompareAndSwapInt32(&maxActive, previous, current) {
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
			atomic.AddInt32(&active, -1)
			unlock()
			done <- struct{}{}
		}()
	}
	for i := 0; i < 2; i++ {
		<-done
	}
	if atomic.LoadInt32(&maxActive) < 2 {
		t.Fatal("locks for different students blocked each other")
	}
}
