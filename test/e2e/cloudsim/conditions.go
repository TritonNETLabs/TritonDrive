package cloudsim

import (
	"fmt"
	"math/rand/v2"
	"time"
)

// Conditions are how an account behaves, changeable at any moment. Rates are
// shares of requests, from 0 to 1, drawn for each request.
type Conditions struct {
	// Each request waits Latency, give or take up to Jitter.
	Latency Duration `json:"latency,omitempty" yaml:"latency"`
	Jitter  Duration `json:"jitter,omitempty" yaml:"jitter"`
	// Up and Down are bandwidths a second, shared by the account's
	// requests; 0 for no limit.
	Up   Size `json:"up,omitempty" yaml:"up"`
	Down Size `json:"down,omitempty" yaml:"down"`
	// Errors is the share answered with a server error; Throttle the share
	// answered as throttled, with RetryAfter if set.
	Errors     float64  `json:"errors,omitempty" yaml:"errors"`
	Throttle   float64  `json:"throttle,omitempty" yaml:"throttle"`
	RetryAfter Duration `json:"retry_after,omitempty" yaml:"retry_after"`
	// Resets is the share whose connection breaks halfway through the
	// transfer; Hangs the share never answered, until the client gives up.
	Resets float64 `json:"resets,omitempty" yaml:"resets"`
	Hangs  float64 `json:"hangs,omitempty" yaml:"hangs"`
	// RPM is how many requests a minute the account takes before
	// throttling the rest of the minute; 0 for no limit.
	RPM int `json:"rpm,omitempty" yaml:"rpm"`
	// Quota is how much the account stores before refusing writes as full;
	// 0 for no limit.
	Quota Size `json:"quota,omitempty" yaml:"quota"`
	// DailyUpload is how much the account takes in uploads a day (UTC)
	// before refusing new ones as rate-limited until the next, as Drive's
	// 750 GB a day; uploads under way finish. 0 for no limit.
	DailyUpload Size `json:"daily_upload,omitempty" yaml:"daily_upload"`
	// RecycleOnly makes a OneDrive account refuse to delete for good:
	// what is deleted goes to its recycle bin, which counts against its
	// space.
	RecycleOnly bool `json:"recycle_only,omitempty" yaml:"recycle_only"`
}

// Validate checks the rates.
func (c Conditions) Validate() error {
	for name, r := range map[string]float64{"errors": c.Errors, "throttle": c.Throttle, "resets": c.Resets, "hangs": c.Hangs} {
		if r < 0 || r > 1 {
			return fmt.Errorf("%s %v: want a share from 0 to 1", name, r)
		}
	}
	if c.Errors+c.Throttle+c.Hangs > 1 {
		return fmt.Errorf("errors, throttle and hangs add up to more than every request")
	}
	if c.RPM < 0 {
		return fmt.Errorf("rpm %d", c.RPM)
	}
	return nil
}

// delay is how long one request waits.
func (c Conditions) delay() time.Duration {
	d := time.Duration(c.Latency)
	if j := int64(c.Jitter); j > 0 {
		d += time.Duration(rand.Int64N(2*j+1) - j)
	}
	return max(d, 0)
}

// Outage modes.
const (
	OutageRefuse = "refuse" // connections are dropped without an answer
	OutageHang   = "hang"   // requests are never answered
	OutageError  = "error"  // requests are answered as unavailable
)

// Outage is an account out of service until a time.
type Outage struct {
	Until time.Time `json:"until"`
	Mode  string    `json:"mode"`
}

func (o *Outage) active(now time.Time) bool { return o != nil && now.Before(o.Until) }
