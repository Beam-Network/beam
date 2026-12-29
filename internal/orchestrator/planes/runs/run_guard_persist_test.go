package runs

import (
	"bytes"
	"os"
	"runtime"
	"testing"
)

func TestStoreWriteWaitingOnAPanickedSectionWritesNothing(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		name := "unlocked by hand"
		if deferred {
			name = "deferred unlock"
		}
		t.Run(name, func(t *testing.T) {
			plane := newRestartPlane(t)
			run := plane.connector()
			plane.start(run)
			run.persist()
			before, err := os.ReadFile(plane.state)
			if err != nil {
				t.Fatal(err)
			}

			changed, panicNow, sectionDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(sectionDone)

				defer func() {
					if value := recover(); value != nil {
						run.contained("test section", value, nil)
					}
				}()
				run.mu.Lock()
				if deferred {
					defer run.mu.Unlock()
				}
				run.epochs["half-changed"] = 99
				close(changed)
				<-panicNow
				panic("half-changed state")
			}()
			<-changed

			written := make(chan struct{})
			go func() {
				defer close(written)
				run.persist()
			}()

			for run.store.mu.TryLock() {
				run.store.mu.Unlock()
				runtime.Gosched()
			}
			close(panicNow)
			<-sectionDone
			<-written

			after, err := os.ReadFile(plane.state)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("the store holds the half-changed state:\n%s", after)
			}
			if !run.NeedsRebuild() {
				t.Fatal("the plane is not marked for a rebuild")
			}
		})
	}
}
