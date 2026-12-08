package cli

import (
	"io"
	"log/slog"
	"os"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	"github.com/steading-ai/skift/internal/admin"
)

// SetDoctorExecutable makes doctor's mcp check start the binary at path,
// or fail with err, and returns how to undo it. In a spec this process is
// the test binary, which is not skift.
func SetDoctorExecutable(path string, err error) (restore func()) {
	doctorExecutable = func() (string, error) { return path, err }
	return func() { doctorExecutable = os.Executable }
}

// RunJobsUnderServe adds jobs to what every serve started from now on runs,
// and returns the function that takes them away again.
func RunJobsUnderServe(jobs ...admin.Job) (restore func()) {
	previous := extraJobs
	extraJobs = append(append([]admin.Job(nil), previous...), jobs...)
	return func() { extraJobs = previous }
}

// RemoteKey is remoteKey, which matches a checkout's remotes to a
// project's vcs_url.
var RemoteKey = remoteKey

// SummariesAfter is what the updates tool hands over once a session
// holding the node heldID, referenced as heldRef, has seen events.
func SummariesAfter(heldID, heldRef string, events []*skiftv1.Event) string {
	held := []*leaseHold{{nodeID: heldID, ref: heldRef}}
	w := newWatcher(nil, nil, func() []*leaseHold { return held }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.cur = newStream()
	for _, ev := range events {
		w.observe(w.cur, ev)
	}
	return w.drain()
}
