package runner

import (
	"context"
	"fmt"
	"time"
)

// The pool's space, its accounts' daily traffic and rebalancing, as
// TritonDrive's API reports them (ADR-0037), for the scenarios that check
// rebalancing and daily limits.

// Pool is what the scenarios read of /api/pool.
type Pool struct {
	Accounts       []PoolAccount `json:"accounts"`
	LogicalBytes   int64         `json:"logical_bytes"`
	DegradedBlocks int64         `json:"degraded_blocks"`
	Space          *Space        `json:"space"`
}

// PoolAccount is an account in the pool: its size as the provider reports
// it and the most the pool may store there, the pool's data in it and the
// data rebalancing would leave there, its daily limits and today's
// traffic, and why it takes no new data, if so.
type PoolAccount struct {
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	Total         int64  `json:"total"`
	Used          int64  `json:"used"`
	Free          int64  `json:"free"`
	Quota         int64  `json:"quota"`
	NeedsSize     bool   `json:"needs_size"`
	Stored        int64  `json:"stored"`
	Shards        int64  `json:"shards"`
	Reserve       int64  `json:"reserve"`
	Target        int64  `json:"target"`
	AutoTarget    int64  `json:"auto_target"`
	DailyUpload   int64  `json:"daily_upload"`
	DailyDownload int64  `json:"daily_download"`
	AutoRebalance bool   `json:"auto_rebalance"`
	Today         Day    `json:"today"`
	Rest          *Rest  `json:"rest"`
}

// Rest is why an account takes no new data for now, and until when.
type Rest struct {
	Reason string    `json:"reason"`
	Until  time.Time `json:"until"`
}

// Day is an account's traffic on a UTC day, by TritonDrive's count.
type Day struct {
	Day        string `json:"day"`
	BytesUp    int64  `json:"bytes_up"`
	BytesDown  int64  `json:"bytes_down"`
	UpkeepUp   int64  `json:"upkeep_up"`
	UpkeepDown int64  `json:"upkeep_down"`
	Requests   int64  `json:"requests"`
	Errors     int64  `json:"errors"`
	Throttled  int64  `json:"throttled"`
}

// Space is the pool's room for data and what rebalancing would add: -1
// figures when no limit is known.
type Space struct {
	Profile    string        `json:"profile"`
	Room       int64         `json:"room"`
	After      int64         `json:"after"`
	AutoAfter  int64         `json:"auto_after"`
	ToMove     int64         `json:"to_move"`
	AutoToMove int64         `json:"auto_to_move"`
	Rebalance  *RebalanceRun `json:"rebalance"`
}

// Gain is the room rebalancing every account would add.
func (s Space) Gain() int64 { return gain(s.Room, s.After) }

// AutoGain is the room automatic rebalancing would add.
func (s Space) AutoGain() int64 { return gain(s.Room, s.AutoAfter) }

func gain(room, after int64) int64 {
	if room < 0 || after < 0 {
		return 0
	}
	return max(0, after-room)
}

// RebalanceRun is the current or last rebalancing run.
type RebalanceRun struct {
	Running     bool       `json:"running"`
	Auto        bool       `json:"auto"`
	Started     time.Time  `json:"started"`
	Finished    *time.Time `json:"finished"`
	ToMove      int64      `json:"to_move"`
	Moved       int64      `json:"moved"`
	PausedUntil *time.Time `json:"paused_until"`
	Stopped     string     `json:"stopped"`
	Error       string     `json:"error"`
}

// Pool reads /api/pool into a fresh value: decoding into an old one keeps
// the fields an answer leaves out, such as a rest that is over.
func (b *Bench) Pool(ctx context.Context) (Pool, error) {
	var p Pool
	err := b.API(ctx, "GET", "/api/pool", nil, &p)
	return p, err
}

// Account is the pool's account of that name.
func (p Pool) Account(name string) (PoolAccount, bool) {
	for _, a := range p.Accounts {
		if a.Name == name {
			return a, true
		}
	}
	return PoolAccount{}, false
}

// UpdateAccount changes an account's pool settings: quota, daily_upload,
// daily_download, auto_rebalance.
func (b *Bench) UpdateAccount(ctx context.Context, name string, change map[string]any) error {
	return b.API(ctx, "PATCH", "/api/accounts/"+name, change, nil)
}

// RefreshAccount has TritonDrive ask the provider for the account's size
// now.
func (b *Bench) RefreshAccount(ctx context.Context, name string) error {
	return b.API(ctx, "POST", "/api/accounts/"+name+"/refresh", nil, nil)
}

// Traffic is an account's traffic by UTC day, oldest first.
func (b *Bench) Traffic(ctx context.Context, name string, days int) ([]Day, error) {
	var out []Day
	err := b.API(ctx, "GET", fmt.Sprintf("/api/accounts/%s/traffic?days=%d", name, days), nil, &out)
	return out, err
}

// WaitRebalance waits until done says the pool's rebalancing run got where
// a scenario wants it, and returns the pool then.
func (b *Bench) WaitRebalance(ctx context.Context, within time.Duration, done func(RebalanceRun) bool) (Pool, error) {
	deadline := time.Now().Add(within)
	for {
		p, err := b.Pool(ctx)
		if err == nil && p.Space != nil && p.Space.Rebalance != nil && done(*p.Space.Rebalance) {
			return p, nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = fmt.Errorf("after %s the run is %+v", within, run(p))
			}
			return p, err
		}
		select {
		case <-ctx.Done():
			return p, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func run(p Pool) any {
	if p.Space == nil || p.Space.Rebalance == nil {
		return "none"
	}
	return *p.Space.Rebalance
}

// NextUTCDay is the start of the UTC day after t's: when a daily limit's
// day ends.
func NextUTCDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
}
