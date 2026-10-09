package runner

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// Security is the security level (ADR-0049), as GET /api/security reports
// it.
type Security struct {
	Level  string   `json:"level"`
	Also   []string `json:"also"`
	Wanted *struct {
		Level string   `json:"level"`
		Also  []string `json:"also"`
	} `json:"wanted"`
	Pending string `json:"pending"`
	Env     bool   `json:"env"`
	// Imported is the level of the machine an imported pool came from,
	// until an administrator chooses.
	Imported *struct {
		Level string   `json:"level"`
		Also  []string `json:"also"`
	} `json:"imported"`
}

// NodeState is what GET /api/state says of a locked node.
type NodeState struct {
	Locked      bool   `json:"locked"`
	Level       string `json:"level"`
	UnlockError string `json:"unlock_error"`
	Pool        bool   `json:"pool"`
}

// SetSecurity changes the security level, as Settings does after the
// administrator's password again, and waits for the master key's
// replacement that follows a raise to finish.
func (b *Bench) SetSecurity(ctx context.Context, level string, also ...string) (Security, error) {
	if also == nil {
		also = []string{}
	}
	var out Security
	if err := b.API(ctx, "PUT", "/api/security", map[string]any{"level": level, "also": also, "password": b.Creds.AdminPassword}, &out); err != nil {
		return out, err
	}
	return out, b.waitRotation(ctx)
}

// SecurityLevel reads the security level, as Settings does.
func (b *Bench) SecurityLevel(ctx context.Context) (Security, error) {
	var out Security
	err := b.API(ctx, "GET", "/api/security", nil, &out)
	return out, err
}

// State reads GET /api/state, which answers while the node is locked.
func (b *Bench) State(ctx context.Context) (NodeState, error) {
	var out NodeState
	err := call(ctx, b.api, b.URL, "GET", "/api/state", nil, &out, true)
	return out, err
}

// SlotKinds lists the kinds of the node's key slots, sorted, as Settings
// shows them.
func (b *Bench) SlotKinds(ctx context.Context) ([]string, error) {
	var st struct {
		Slots []struct {
			Kind string `json:"kind"`
		} `json:"slots"`
	}
	if err := b.API(ctx, "GET", "/api/keys", nil, &st); err != nil {
		return nil, err
	}
	var kinds []string
	for _, s := range st.Slots {
		kinds = append(kinds, s.Kind)
	}
	slices.Sort(kinds)
	return kinds, nil
}

// KillAndStart is KillAndRestart for a node that may start locked: it waits
// only until TritonDrive answers, not for its pool.
func (b *Bench) KillAndStart(ctx context.Context) error {
	d, err := b.engine()
	if err != nil {
		return err
	}
	id, err := d.container(ctx, "tritond")
	if err != nil {
		return err
	}
	if err := d.do(ctx, "POST", "/containers/"+id+"/kill?signal=KILL", nil, nil); err != nil {
		return err
	}
	if err := d.waitStopped(ctx, id, time.Minute); err != nil {
		return err
	}
	if err := d.start(ctx, id, 3*time.Minute); err != nil {
		return err
	}
	return b.waitFor(ctx, "TritonDrive after its restart", func() error {
		_, err := b.State(ctx)
		return err
	})
}

// WaitUnlocked waits up to within for the node to be unlocked with its pool
// open, and says how long it took.
func (b *Bench) WaitUnlocked(ctx context.Context, within time.Duration) (time.Duration, error) {
	start := time.Now()
	for deadline := start.Add(within); ; {
		st, err := b.State(ctx)
		if err == nil && !st.Locked && st.Pool {
			return time.Since(start), b.waitPoolOpen(ctx)
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("still locked %s on: %+v, %v", within, st, err)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Unlock unlocks a locked node as its locked page does, with the
// administrator's sign-in.
func (b *Bench) Unlock(ctx context.Context) error {
	var out struct {
		Locked bool   `json:"locked"`
		Error  string `json:"error"`
	}
	if err := call(ctx, b.api, b.URL, "POST", "/api/unlock", map[string]string{"username": b.Creds.Admin, "password": b.Creds.AdminPassword}, &out, true); err != nil {
		return err
	}
	if out.Locked {
		return fmt.Errorf("still locked after the sign-in: %s", out.Error)
	}
	return nil
}

// waitRotation waits for a master key rotation under way to finish.
func (b *Bench) waitRotation(ctx context.Context) error {
	for {
		var st struct {
			Rotation *Rotation `json:"rotation"`
		}
		if err := b.API(ctx, "GET", "/api/keys", nil, &st); err != nil {
			return err
		}
		if r := st.Rotation; r == nil || !r.Running {
			if r != nil && r.Error != "" {
				return fmt.Errorf("the rotation stopped at %s: %s", r.Stage, r.Error)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
