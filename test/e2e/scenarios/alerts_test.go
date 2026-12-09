package scenarios

import (
	"context"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The bench's alert webhook (ADR-0050), for the scenarios that check what
// TritonDrive tells its administrators, and how soon.

// alertHook adds the bench's webhook as an alert destination for a
// scenario, and records how long a test alert takes to reach it. It is
// removed at the scenario's end.
func alertHook(r *runner.Run) *runner.AlertHook {
	r.T.Helper()
	h, err := r.B.AlertHook(r.Ctx)
	if err != nil {
		r.Fatalf("%v", err)
	}
	r.T.Cleanup(func() {
		if err := h.Close(context.Background()); err != nil {
			r.T.Logf("removing the alert webhook: %v", err)
		}
	})
	took, err := h.Test(r.Ctx)
	if err != nil {
		r.Fatalf("%v", err)
	}
	r.Record(runner.Measure{What: fmt.Sprintf("a test alert reached the webhook %d ms after it was asked for", took.Milliseconds())})
	return h
}

// alerted waits for an alert, and records how long after from it came:
// after says after what.
func alerted(r *runner.Run, h *runner.AlertHook, title string, from time.Time, after string, within time.Duration) runner.Alert {
	r.T.Helper()
	a, err := h.Wait(r.Ctx, title, from, within)
	if err != nil {
		r.Errorf("%v", err)
		return a
	}
	r.Record(runner.Measure{What: fmt.Sprintf("alert %q came %.1f s after %s", title, a.Got.Sub(from).Seconds(), after)})
	return a
}
