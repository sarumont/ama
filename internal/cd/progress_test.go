package cd

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"slices"
	"testing"
)

// whipperStdout and whipperStderr imitate whipper 0.10.0's rip output for
// a 4-track disc (see progress.go for where each line comes from): the
// SyncRunner meter is '\r'-terminated and space-padded on stdout, and the
// per-track announcement is a logger line on stderr.
const (
	whipperStdout = "Reading table  50 %         \r" +
		"Reading track 2 of 4 (1 of 9) ...   0 %  \r" +
		"Reading track 2 of 4 (1 of 9) ...  50 %  \r" +
		"                                         \r" +
		"Verifying track 2 of 4 (3 of 9) ...  50 %\r" +
		"Encoding track (5 of 9) ...  80 %        \r" +
		"Peak level: 0.977142\nRip quality: 100.00%\n"
	whipperStderr = "INFO:whipper.command.cd:ripping track 3 of 4 (try 2): 03 - Song.flac\n"
)

func TestProgressParser(t *testing.T) {
	var got []Progress
	p := &progressParser{onProgress: func(pr Progress) { got = append(got, pr) }}
	out, errw := p.writer(), p.writer()

	// Split mid-line to exercise buffering across writes.
	_, _ = io.WriteString(out, whipperStdout[:40])
	_, _ = io.WriteString(out, whipperStdout[40:])
	_, _ = io.WriteString(errw, whipperStderr)

	want := []Progress{
		{Track: 2, Tracks: 4, Percent: 25},    // reading 0%
		{Track: 2, Tracks: 4, Percent: 31.25}, // reading 50% = track 25% of the way
		{Track: 2, Tracks: 4, Percent: 43.75}, // verifying 50% = track 75%
		{Track: 3, Tracks: 4, Percent: 50},    // track 3 starting
	}
	if !slices.Equal(got, want) {
		t.Errorf("progress:\n got  %+v\n want %+v", got, want)
	}
}

// teeFakeRunner is a fakeRunner that also streams its canned output, the
// way ExecRunner does.
type teeFakeRunner struct{ fakeRunner }

func (f *teeFakeRunner) RunCaptureTee(ctx context.Context, outTee, errTee io.Writer, name string, args ...string) ([]byte, []byte, error) {
	_, _ = outTee.Write(f.stdout)
	_, _ = errTee.Write(f.stderr)
	return f.RunCapture(ctx, name, args...)
}

func TestRipReportsProgress(t *testing.T) {
	outputRoot := t.TempDir()
	writeLogFixture(t, outputRoot, "success.log")
	var got []Progress
	client := &Client{
		Runner:      &teeFakeRunner{fakeRunner{stdout: []byte(whipperStdout), stderr: []byte(whipperStderr)}},
		ReadOffsets: testOffsets,
		OnProgress:  func(p Progress) { got = append(got, p) },
	}
	if _, err := client.Rip(context.Background(), "/dev/sr0", testRelease(), outputRoot); err != nil {
		t.Fatalf("Rip: %v", err)
	}
	if len(got) != 4 || got[3] != (Progress{Track: 3, Tracks: 4, Percent: 50}) {
		t.Errorf("progress = %+v, want 4 reports ending at track 3 of 4", got)
	}
}

func TestExecRunnerTeesOutput(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	var outTee, errTee bytes.Buffer
	stdout, stderr, err := ExecRunner{ConfigHome: t.TempDir()}.RunCaptureTee(
		context.Background(), &outTee, &errTee, "sh", "-c", "printf out; printf err >&2")
	if err != nil {
		t.Fatalf("RunCaptureTee: %v", err)
	}
	if string(stdout) != "out" || outTee.String() != "out" || string(stderr) != "err" || errTee.String() != "err" {
		t.Errorf("stdout=%q tee=%q stderr=%q tee=%q", stdout, outTee.String(), stderr, errTee.String())
	}
}
