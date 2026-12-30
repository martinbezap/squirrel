package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// freedOnNas is requiringNas with a.txt freed on the word of nas.
func freedOnNas(t *testing.T) *peerWord {
	t.Helper()
	p := requiringNas(t)
	p.requireFreed(t, "a.txt")
	return p
}

func (p *peerWord) requireFreed(t *testing.T, rel string) {
	t.Helper()
	if res := p.offload(t, rel); res.Outcome != offload.OutcomeOffloaded {
		t.Fatalf("offload %s = %+v, want it freed", rel, res)
	}
}

func (p *peerWord) verifyNas(t *testing.T) RemoteVerifyReport {
	t.Helper()
	rep, err := VerifyMachine(context.Background(), p.lap, p.nasNode)
	if err != nil {
		t.Fatalf("VerifyMachine: %v", err)
	}
	return rep
}

// requireLost verifies nas and requires a.txt reported lost for why.
func (p *peerWord) requireLost(t *testing.T, why string) {
	t.Helper()
	rep := p.verifyNas(t)
	if len(rep.Lost) != 1 || rep.Lost[0] != (LostFreedFile{Name: "pics/a.txt", Why: why}) || rep.Clean() {
		t.Fatalf("lost = %+v, want pics/a.txt: %s", rep.Lost, why)
	}
}

func (p *peerWord) requireHeld(t *testing.T) {
	t.Helper()
	rep := p.verifyNas(t)
	if len(rep.Lost) != 0 || !rep.Clean() || rep.Freed != 1 {
		t.Fatalf("report = %+v, want the one freed file held", rep)
	}
}

// alarmOfNas is the detail of the alarm standing against nas, "" without one.
func (p *peerWord) alarmOfNas(t *testing.T) string {
	t.Helper()
	alarm, err := p.lap.GetDestinationAlarm(context.Background(), "nas")
	if store.IsNotFound(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return alarm.Detail
}

func (p *peerWord) ackNas(t *testing.T) []store.AcknowledgedLoss {
	t.Helper()
	losses, err := p.lap.AcknowledgeDestinationAlarm(context.Background(), "nas", "tester", 0)
	if err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	return losses
}

// nasDamages changes a.txt on nas and leaves its size and time.
func nasDamages(t *testing.T, p *peerWord) {
	t.Helper()
	path := filepath.Join(p.nasVol.Path, "a.txt")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(p.nasVol.Path, "a.txt"), strings.Repeat("x", int(info.Size())))
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// nasKeepsAConflictCopy puts other content at a.txt and the old one beside it.
func nasKeepsAConflictCopy(t *testing.T, p *peerWord) {
	t.Helper()
	nasMoves(t, p)
	nasRewrites(t, p)
}

func TestVerifyMachineFindsWhatNasLost(t *testing.T) {
	const gone = "the file is gone from its disk"
	cases := []struct {
		name string
		lose func(*testing.T, *peerWord)
		why  string
	}{
		{"deleted", nasRemoves, gone},
		{"deleted and indexed", thenIndexed(nasRemoves), "its index marks the file missing"},
		{"changed and indexed", thenIndexed(nasRewrites), "it has other content at this path"},
		{"damaged and audited", thenIndexed(nasDamages), "it has other content at this path"},
		{"renamed", nasMoves, gone},
		{"freed by nas", nasFrees, "it offloaded the file itself"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := freedOnNas(t)
			p.requireHeld(t)
			c.lose(t, p)

			p.requireLost(t, c.why)

			if got, want := p.alarmOfNas(t), "the offloaded file pics/a.txt is lost"; got != want {
				t.Errorf("alarm = %q, want %q", got, want)
			}
			history, err := p.lap.VerifyHistory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if f := history.Standing["nas"]; !f.FoundLoss || f.Reason != "the offloaded file pics/a.txt is lost" {
				t.Errorf("standing failure = %+v, want the loss", f)
			}
		})
	}
}

// TestVerifyMachineCountsAFileThatOnlyMovedAsHeld: the content is on nas, listed
// and on disk at another path of the volume.
func TestVerifyMachineCountsAFileThatOnlyMovedAsHeld(t *testing.T) {
	for name, move := range map[string]func(*testing.T, *peerWord){
		"renamed and indexed": thenIndexed(nasMoves),
		"conflict copy":       thenIndexed(nasKeepsAConflictCopy),
	} {
		t.Run(name, func(t *testing.T) {
			p := freedOnNas(t)
			move(t, p)

			p.requireHeld(t)

			if detail := p.alarmOfNas(t); detail != "" {
				t.Errorf("alarm = %q, want none", detail)
			}
		})
	}
}

// TestVerifyMachineSeesDamageAfterADeepAudit: before nas has read the content
// again, its size and time are all the answer rests on.
func TestVerifyMachineSeesDamageAfterADeepAudit(t *testing.T) {
	p := freedOnNas(t)
	nasDamages(t, p)

	p.requireHeld(t)

	if _, err := index.Index(context.Background(), p.nas, p.nasVol.Path, index.Options{Name: "pics", Kind: store.RunKindAudit}); err != nil {
		t.Fatal(err)
	}
	p.requireLost(t, "it has other content at this path")
}

// TestVerifyMachineRaisesAgainAfterTheFileWasBack: an acknowledgement covers one
// loss, and a file that is back loses its record.
func TestVerifyMachineRaisesAgainAfterTheFileWasBack(t *testing.T) {
	p := freedOnNas(t)
	nasRemoves(t, p)
	p.requireLost(t, "the file is gone from its disk")
	if losses := p.ackNas(t); len(losses) != 1 || *losses[0].Freed != (store.FreedName{Volume: "pics", Path: "a.txt"}) {
		t.Fatalf("acknowledged %+v, want pics/a.txt", losses)
	}
	if rep := p.verifyNas(t); !rep.Clean() || len(rep.LostAcknowledged) != 1 || p.alarmOfNas(t) != "" {
		t.Fatalf("report = %+v, alarm %q, want the acknowledged loss alone", rep, p.alarmOfNas(t))
	}

	writeFile(t, filepath.Join(p.nasVol.Path, "a.txt"), "a photo")
	p.requireHeld(t)
	nasRemoves(t, p)

	p.requireLost(t, "the file is gone from its disk")
	if p.alarmOfNas(t) == "" {
		t.Error("no alarm for the second loss")
	}
}

// TestVerifyMachineRaisesForAFileFreedAgain: the file came back here and was
// freed again before any check, so the old acknowledgement covers nothing.
func TestVerifyMachineRaisesForAFileFreedAgain(t *testing.T) {
	p := freedOnNas(t)
	nasRemoves(t, p)
	p.requireLost(t, "the file is gone from its disk")
	p.ackNas(t)

	p.lapAdds(t, "a.txt", "a photo")
	writeFile(t, filepath.Join(p.nasVol.Path, "a.txt"), "a photo")
	p.requireFreed(t, "a.txt")
	nasRemoves(t, p)

	p.requireLost(t, "the file is gone from its disk")
	if p.alarmOfNas(t) == "" {
		t.Error("no alarm for the loss of the file freed again")
	}
}

// TestVerifyMachineEndsTheAlarmOfAFileBroughtBackHere: with nothing freed any
// more the pass records a run without asking nas, which ends the alarm.
func TestVerifyMachineEndsTheAlarmOfAFileBroughtBackHere(t *testing.T) {
	p := freedOnNas(t)
	nasRemoves(t, p)
	p.requireLost(t, "the file is gone from its disk")
	writeFile(t, filepath.Join(p.lapVol.Path, "a.txt"), "a photo")
	indexPics(t, p.lap, p.lapVol)
	p.nasNode = unreachableNas(t)

	rep := p.verifyNas(t)

	if rep.RunID == 0 || rep.Freed != 0 || !rep.AlarmCleared || p.alarmOfNas(t) != "" {
		t.Fatalf("report = %+v, want a run that clears the alarm", rep)
	}
}

func unreachableNas(t *testing.T) *config.Node {
	t.Helper()
	down := httptest.NewServer(nil)
	down.Close()
	endpoint, err := url.Parse(down.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &config.Node{Name: "nas", Endpoint: endpoint, Token: "test-token"}
}

// TestVerifyMachineWithNothingFreedAsksNobody records no run.
func TestVerifyMachineWithNothingFreedAsksNobody(t *testing.T) {
	p := requiringNas(t)
	p.nasNode = unreachableNas(t)
	before := p.lapRuns(t)

	rep := p.verifyNas(t)

	if rep.RunID != 0 || p.lapRuns(t) != before {
		t.Fatalf("report = %+v, runs %d → %d, want no run", rep, before, p.lapRuns(t))
	}
}

func (p *peerWord) lapRuns(t *testing.T) int {
	t.Helper()
	runs, err := p.lap.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	return len(runs)
}

// TestVerifyMachineThatCantAnswerChangesNothing: the pass fails, and raises and
// clears nothing.
func TestVerifyMachineThatCantAnswerChangesNothing(t *testing.T) {
	cases := []struct {
		name  string
		stop  func(*testing.T, *peerWord)
		error string
	}{
		{"unreachable", func(t *testing.T, p *peerWord) { p.nasNode = unreachableNas(t) }, "connect"},
		{"offloading", func(t *testing.T, p *peerWord) {
			v, err := p.nas.GetVolumeByName(context.Background(), "pics")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.nas.BeginOffloadRunIfClear(context.Background(), v.ID); err != nil {
				t.Fatal(err)
			}
		}, syncproto.HeldWhyFreeing},
		{"folder not mounted", func(t *testing.T, p *peerWord) {
			indexPics(t, p.nas, p.nasVol)
			if err := os.Rename(p.nasVol.Path, p.nasVol.Path+".away"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(p.nasVol.Path, 0o755); err != nil {
				t.Fatal(err)
			}
		}, "no .squirrel-volume marker"},
	}
	for _, c := range cases {
		for _, alarmed := range []bool{false, true} {
			t.Run(c.name+map[bool]string{true: " under an alarm"}[alarmed], func(t *testing.T) {
				p := freedOnNas(t)
				if alarmed {
					nasRemoves(t, p)
					p.requireLost(t, "the file is gone from its disk")
					writeFile(t, filepath.Join(p.nasVol.Path, "a.txt"), "a photo")
				}
				before := p.alarmOfNas(t)
				c.stop(t, p)

				rep, err := VerifyMachine(context.Background(), p.lap, p.nasNode)

				if err == nil || !strings.Contains(err.Error(), c.error) {
					t.Fatalf("err = %v, want %q", err, c.error)
				}
				if len(rep.Lost) != 0 || rep.AlarmRaised || rep.AlarmCleared || p.alarmOfNas(t) != before {
					t.Errorf("report = %+v, alarm %q → %q, want both left as they were", rep, before, p.alarmOfNas(t))
				}
				run, err := p.lap.GetRun(context.Background(), rep.RunID)
				if err != nil || run.Status != store.RunStatusFailed {
					t.Errorf("run = %+v, %v; want failed", run, err)
				}
			})
		}
	}
}

// whileAsking serves nas behind a front that hands each question to during
// before it passes it on.
func (p *peerWord) whileAsking(t *testing.T, during func(syncproto.HeldRequest)) {
	t.Helper()
	proxy := httputil.NewSingleHostReverseProxy(p.nasNode.Endpoint)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		var held syncproto.HeldRequest
		if err == nil {
			err = json.Unmarshal(body, &held)
		}
		if err != nil {
			t.Error(err)
		}
		during(held)
		req.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(front.Close)
	endpoint, err := url.Parse(front.URL)
	if err != nil {
		t.Fatal(err)
	}
	node := *p.nasNode
	node.Endpoint = endpoint
	p.nasNode = &node
}

// endLapRun ends the laptop's running check from outside, as `squirrel runs
// fail` does.
func (p *peerWord) endLapRun(t *testing.T) {
	t.Helper()
	runs, err := p.lap.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Error(err)
		return
	}
	for _, run := range runs {
		if run.Kind != store.RunKindAudit || run.Status != store.RunStatusRunning {
			continue
		}
		if err := p.lap.FinishRun(context.Background(), run.ID, store.RunStatusFailed, "ended by hand", 0); err != nil {
			t.Error(err)
		}
	}
}

// TestVerifyMachineEndedFromOutsideEndsNothing: nas has the file back, and the
// run that hears so has ended, so the alarm and the record stay.
func TestVerifyMachineEndedFromOutsideEndsNothing(t *testing.T) {
	p := freedOnNas(t)
	nasRemoves(t, p)
	p.requireLost(t, "the file is gone from its disk")
	writeFile(t, filepath.Join(p.nasVol.Path, "a.txt"), "a photo")
	p.whileAsking(t, func(syncproto.HeldRequest) { p.endLapRun(t) })

	_, err := VerifyMachine(context.Background(), p.lap, p.nasNode)

	if err == nil || p.alarmOfNas(t) == "" {
		t.Fatalf("err = %v, alarm %q, want the ended pass to fail and the alarm to stay", err, p.alarmOfNas(t))
	}
	if losses := p.ackNas(t); len(losses) != 1 {
		t.Errorf("acknowledged %+v, want the record still there", losses)
	}
}

// TestVerifyMachineRecordsNoLossOfAFileThatIsBackHere: the laptop brings the
// file back while the question is under way.
func TestVerifyMachineRecordsNoLossOfAFileThatIsBackHere(t *testing.T) {
	p := freedOnNas(t)
	nasRemoves(t, p)
	p.whileAsking(t, func(syncproto.HeldRequest) {
		writeFile(t, filepath.Join(p.lapVol.Path, "a.txt"), "a photo")
		indexPics(t, p.lap, p.lapVol)
	})

	rep := p.verifyNas(t)

	if len(rep.Lost) != 0 || p.alarmOfNas(t) != "" {
		t.Fatalf("report = %+v, alarm %q, want no loss of a file that is here", rep, p.alarmOfNas(t))
	}
}

// TestVerifyMachineAsksOnlyAboutFilesFreedOnItsWord: b.txt was freed on the
// word of the laptop's own backup alone.
func TestVerifyMachineAsksOnlyAboutFilesFreedOnItsWord(t *testing.T) {
	p := freedOnNas(t)
	freedOnOwnBackup(t, p, "b.txt")
	var asked []string
	p.whileAsking(t, func(req syncproto.HeldRequest) {
		for _, f := range req.Files {
			asked = append(asked, f.Path)
		}
	})

	p.requireHeld(t)

	if !slices.Equal(asked, []string{"a.txt"}) {
		t.Errorf("asked about %v, want a.txt alone", asked)
	}
}

// freedOnOwnBackup frees rel on the word of a disk the laptop pushes to itself.
func freedOnOwnBackup(t *testing.T, p *peerWord, rel string) {
	t.Helper()
	writeFile(t, filepath.Join(p.lapVol.Path, rel), "an old photo")
	_, own := loadOffsite(t, p.lapVol.Path, filepath.Join(t.TempDir(), "backup"))
	pushOffsite(t, p.lap, p.lapVol, own)
	rep, err := offload.Offload(context.Background(), p.lap, p.lapVol.Path, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{rel}, Require: []string{own.Name}, RequireDests: declared(own), Looks: looking(declared(own), p.lapVol.Path),
	})
	if err != nil || rep.Offloaded != 1 {
		t.Fatalf("offload %s on the backup: results=%+v err=%v", rel, rep.Results, err)
	}
}

// TestVerifyMachineAsksOnInOtherVolumesAfterOneFails: a volume nas can't answer
// for fails the pass and hides no loss in another.
func TestVerifyMachineAsksOnInOtherVolumesAfterOneFails(t *testing.T) {
	p := freedOnNas(t)
	freedInAVolumeNasForgot(t, p)
	nasRemoves(t, p)

	rep, err := VerifyMachine(context.Background(), p.lap, p.nasNode)

	if err == nil || !strings.Contains(err.Error(), `volume "docs"`) {
		t.Fatalf("err = %v, want the volume nas does not declare", err)
	}
	if len(rep.Lost) != 1 || rep.Lost[0].Name != "pics/a.txt" || p.alarmOfNas(t) == "" {
		t.Errorf("report = %+v, want pics/a.txt lost and the alarm up", rep)
	}
}

// freedInAVolumeNasForgot records, on the laptop, a file of the volume docs as
// freed on the word of nas, which declares no such volume.
func freedInAVolumeNasForgot(t *testing.T, p *peerWord) {
	t.Helper()
	ctx := context.Background()
	docs := &config.Volume{Name: "docs", Path: t.TempDir()}
	writeFile(t, filepath.Join(docs.Path, "letter.txt"), "a letter")
	indexPics(t, p.lap, docs)
	v, err := p.lap.GetVolumeByName(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	row, err := p.lap.GetByPath(ctx, v.ID, "letter.txt")
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := p.lap.BeginOffloadRunIfClear(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		p.lap.AppendRunAudit(ctx, store.RunAuditEntry{RunID: run, Transition: store.TransitionOffloadRequire, Note: "nas"}),
		p.lap.MarkOffloaded(ctx, v.ID, row.Path, row.ContentID, run),
		p.lap.FinishRun(ctx, run, store.RunStatusSuccess, "", 1),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}
