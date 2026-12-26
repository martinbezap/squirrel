package agent

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

const patience = 5 * time.Second

func returnsSoon(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(patience):
		t.Fatalf("%s did not return", what)
	}
}

func receiveSoon[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(patience):
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

func TestSchedulerCheckRunsBesideTheLoop(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "idle"})
	sch := f.scheduler()
	started, release := make(chan string, 8), make(chan struct{})
	sch.verifyRun = func(_ context.Context, destination string) VerifyRunReport {
		started <- destination
		<-release
		return VerifyRunReport{RunID: 1, Status: store.RunStatusSuccess}
	}
	sch.verifyEvery = map[string]time.Duration{"a": week, "b": week}
	var pulls int
	sch.durabilityPull = func(context.Context, *config.Volume, string) DurabilityPullReport {
		pulls++
		return DurabilityPullReport{Status: store.RunStatusSuccess}
	}
	sch.pullEvery = map[string]time.Duration{"nas": time.Hour}
	ctx := context.Background()

	returnsSoon(t, "the tick that starts a check", func() { sch.tick(ctx) })
	if got := receiveSoon(t, "first check", started); got != "a" {
		t.Fatalf("first check is of %q, want a", got)
	}
	f.clock.Add(time.Hour)
	returnsSoon(t, "a tick during a check", func() { sch.tick(ctx) })
	if pulls != 2 {
		t.Errorf("pulls = %d, want the second one during the check", pulls)
	}
	select {
	case destination := <-started:
		t.Fatalf("a check of %q started while another ran", destination)
	case <-time.After(50 * time.Millisecond):
	}

	release <- struct{}{}
	for deadline := time.Now().Add(patience); len(started) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the next due destination never started")
		}
		sch.tick(ctx)
	}
	if got := <-started; got != "b" {
		t.Errorf("second check is of %q, want b", got)
	}
	close(release)
}

func TestSchedulerShutdownWaitsForACheck(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "idle"})
	sch := f.scheduler()
	sch.tickEvery = time.Millisecond
	started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	sch.verifyRun = func(ctx context.Context, _ string) VerifyRunReport {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		return VerifyRunReport{Err: ctx.Err()}
	}
	sch.verifyEvery = map[string]time.Duration{"a": week}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		sch.run(ctx)
	}()

	receiveSoon(t, "check", started)
	cancel()
	receiveSoon(t, "cancellation of the check", cancelled)
	select {
	case <-stopped:
		t.Fatal("the scheduler stopped while a check was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	receiveSoon(t, "end of the scheduler", stopped)
}

func TestSchedulerRefusedCheckLetsTheOthersStart(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "idle"})
	sch := f.scheduler()
	var checked []string
	sch.verifyRun = func(_ context.Context, destination string) VerifyRunReport {
		checked = append(checked, destination)
		if destination == "a" {
			return VerifyRunReport{Err: fmt.Errorf("%w; wait", store.ErrVerifyRunning)}
		}
		return VerifyRunReport{RunID: 1, Status: store.RunStatusSuccess}
	}
	sch.verifyEvery = map[string]time.Duration{"a": week, "b": week, "c": week}

	for range 5 {
		tickAndCheck(context.Background(), sch)
		f.clock.Add(DefaultSchedulerTick)
	}
	if want := []string{"a", "b", "c", "a", "a"}; !slices.Equal(checked, want) {
		t.Errorf("checked %v, want %v", checked, want)
	}
}

// tickAndCheck runs one tick and waits for the check it started, if any.
func tickAndCheck(ctx context.Context, sch *scheduler) {
	sch.tick(ctx)
	sch.waitForCheck()
}
