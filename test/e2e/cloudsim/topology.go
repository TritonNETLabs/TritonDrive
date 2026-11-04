// Package cloudsim simulates the cloud accounts TritonDrive stores its blocks
// in, for the end-to-end bench (PLAN.md): several accounts of each kind at
// once, with conditions -- latency, bandwidth, errors, throttling, hangs,
// broken connections, quotas, outages, revoked credentials -- that can be
// changed while tests run, and data that can be damaged on demand.
//
// Every account's requests pass one fault layer (faults.go), whatever the
// provider, and its data is files on disk that data faults act on
// (data.go):
//
//   - S3 accounts are an embedded versitygw (ADR-0032) over its own
//     file-system backend, behind a proxy that applies the faults: one
//     gateway, each account a bucket and an access key (s3.go).
//   - Google Drive accounts are Drive v3 and Google's OAuth, written here,
//     served over HTTPS for Google's own host names with certificates from a
//     test CA (drive.go, google.go).
//   - OneDrive accounts are Microsoft Graph's app folder and Microsoft's
//     sign-in for personal accounts, written here too, over HTTPS for
//     Microsoft's own host names (onedrive.go, microsoft.go).
//   - Disk accounts are folders on a volume TritonDrive mounts too, for its
//     folder provider. TritonDrive reaches them without cloudsim, so only
//     data faults apply.
//
// A control API reports every account and changes it (control.go); the
// cloudsim command drives it.
package cloudsim

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Kinds of account.
const (
	KindS3       = "s3"
	KindDrive    = "drive"
	KindOneDrive = "onedrive"
	KindDisk     = "disk"
)

// Topology is a bench's accounts, as a topology file gives them:
//
//	accounts:
//	  - kind: drive
//	    count: 5
//	    quota: 15GiB
//	    token_lifetime: 2m
//	    conditions: { latency: 80ms, jitter: 20ms, up: 20Mbit, down: 100Mbit }
//	  - kind: s3
//	    count: 3
//	    size: 1TiB
//	    conditions: { latency: 40ms }
//	  - kind: disk
//	    count: 2
//	  - kind: drive
//	    spare: true
//	  - kind: onedrive
//	    quota: 1TiB
type Topology struct {
	Accounts []Group `yaml:"accounts"`
}

// Group is a number of accounts of one kind, alike.
type Group struct {
	Kind  string `yaml:"kind"`
	Count int    `yaml:"count"`
	// Quota is each account's storage; 0 for none.
	Quota Size `yaml:"quota"`
	// Size is the most TritonDrive is told it may store in each account,
	// as an administrator sets it; 0 for all the account has free. An
	// account that reports no size -- S3, or Drive without a Quota -- needs
	// one (ADR-0014).
	Size Size `yaml:"size"`
	// TokenLifetime is how long a Drive or OneDrive account's access
	// tokens last; short ones make TritonDrive refresh often. Default 10
	// minutes for Drive, an hour for OneDrive.
	TokenLifetime Duration   `yaml:"token_lifetime"`
	Conditions    Conditions `yaml:"conditions"`
	// Spare accounts are registered in TritonDrive but kept out of the
	// bench's pool, for a scenario to add.
	Spare bool `yaml:"spare"`
}

// LoadTopology reads a topology file.
func LoadTopology(path string) (Topology, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Topology{}, err
	}
	var t Topology
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil {
		return Topology{}, fmt.Errorf("topology %s: %w", path, err)
	}
	return t, nil
}

// Account is one simulated account, as the control API reports it: what
// TritonDrive needs to register it, its conditions and state, and what it
// has served.
type Account struct {
	Name string `json:"name"`
	Kind string `json:"kind"`

	// An S3 account's endpoint, region, bucket and keys.
	Endpoint  string `json:"endpoint,omitempty"`
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	AccessKey string `json:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`

	// A Drive or OneDrive account's address, and a refresh token for it:
	// tests that skip the sign-in use it. (A Drive account's sign-in gives
	// this one; a OneDrive account's gives a new one each time.)
	Email         string   `json:"email,omitempty"`
	RefreshToken  string   `json:"refresh_token,omitempty"`
	TokenLifetime Duration `json:"token_lifetime,omitempty"`
	// RefreshIssued is when a OneDrive account's newest refresh token was
	// issued: Microsoft gives a new one at every refresh.
	RefreshIssued time.Time `json:"refresh_issued,omitzero"`

	// A disk account's folder, as TritonDrive and cloudsim both see it.
	Path string `json:"path,omitempty"`
	// Spare and Size are a Group's.
	Spare bool `json:"spare,omitempty"`
	Size  Size `json:"size,omitempty"`

	Conditions Conditions `json:"conditions"`
	// Outage and Revoked are the account's state, set through the control
	// API.
	Outage  *Outage `json:"outage,omitempty"`
	Revoked bool    `json:"revoked,omitempty"`

	// Stored and Objects are what the account holds; Bin is what a
	// OneDrive account's recycle bin holds besides, which counts against
	// its space.
	Stored  int64 `json:"stored"`
	Objects int   `json:"objects"`
	Bin     int64 `json:"bin,omitempty"`
	// Counters are what it has served and the faults it injected.
	Counters Counters `json:"counters"`
}

// Counters are an account's traffic.
type Counters struct {
	Requests int64 `json:"requests"`
	// Deletes are the requests among them that delete. TritonDrive deletes
	// in the background -- released blocks an hour on, retired packs -- so
	// the deletes during a measure are seldom its own.
	Deletes  int64            `json:"deletes"`
	BytesIn  int64            `json:"bytes_in"`
	BytesOut int64            `json:"bytes_out"`
	Faults   map[string]int64 `json:"faults,omitempty"`
}

// Expand expands the topology into accounts named for their kind and
// number: s3-1, drive-2, onedrive-1, disk-1. Keys and tokens follow from
// the name, so
// they are the same at every start.
func (t Topology) Expand(s3Endpoint, disks string) ([]Account, error) {
	var out []Account
	n := map[string]int{}
	for _, g := range t.Accounts {
		if g.Count < 0 {
			return nil, fmt.Errorf("topology: %d %s accounts", g.Count, g.Kind)
		}
		for range max(g.Count, 1) {
			n[g.Kind]++
			name := fmt.Sprintf("%s-%d", g.Kind, n[g.Kind])
			a := Account{Name: name, Kind: g.Kind, Conditions: g.Conditions, Spare: g.Spare, Size: g.Size}
			if g.Quota > 0 {
				a.Conditions.Quota = g.Quota
			}
			switch g.Kind {
			case KindS3:
				a.Endpoint, a.Region, a.Bucket = s3Endpoint, "us-east-1", "bench-"+name
				a.AccessKey = "SIM" + strings.ToUpper(strings.ReplaceAll(name, "-", ""))
				a.SecretKey = derive(name, "secret")
			case KindDrive:
				a.Email = name + "@cloudsim.test"
				a.RefreshToken = "1//" + derive(name, "refresh")
				a.TokenLifetime = g.TokenLifetime
				if a.TokenLifetime == 0 {
					a.TokenLifetime = Duration(10 * time.Minute)
				}
			case KindOneDrive:
				a.Email = name + "@cloudsim.test"
				a.RefreshToken = "M.C5" + derive(name, "refresh")
				a.TokenLifetime = g.TokenLifetime
				if a.TokenLifetime == 0 {
					a.TokenLifetime = Duration(time.Hour)
				}
			case KindDisk:
				a.Path = filepath.ToSlash(filepath.Join(disks, name))
			default:
				return nil, fmt.Errorf("topology: unknown kind %q (s3, drive, onedrive, disk)", g.Kind)
			}
			out = append(out, a)
		}
	}
	return out, nil
}

// derive makes a stable secret from an account's name.
func derive(name, what string) string {
	sum := sha256.Sum256([]byte("cloudsim/" + name + "/" + what))
	return hex.EncodeToString(sum[:20])
}

// Duration is a time.Duration written as Go writes it: "40ms", "1.5s".
type Duration time.Duration

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("negative duration %s", b)
	}
	*d = Duration(v)
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error { return d.UnmarshalText([]byte(n.Value)) }

// UnmarshalJSON takes "40ms", or a number of seconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	if s, err := strconv.Unquote(string(b)); err == nil {
		return d.UnmarshalText([]byte(s))
	}
	v, err := strconv.ParseFloat(string(b), 64)
	if err != nil || v < 0 {
		return fmt.Errorf("duration %s: want \"40ms\" or a number of seconds", b)
	}
	*d = Duration(v * float64(time.Second))
	return nil
}

// Size is a number of bytes: "15GiB", "500MB", "4096", or in bits,
// "20Mbit" -- an eighth as many bytes. Bandwidths are Sizes a second.
type Size int64

var units = map[string]float64{
	"": 1, "b": 1, "kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
	"bit": 1.0 / 8, "kbit": 1e3 / 8, "mbit": 1e6 / 8, "gbit": 1e9 / 8,
}

// ParseSize reads a Size.
func ParseSize(s string) (Size, error) {
	t := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "/s"))
	i := strings.IndexFunc(t, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	num, unit := t, ""
	if i >= 0 {
		num, unit = t[:i], strings.TrimSpace(t[i:])
	}
	v, err := strconv.ParseFloat(num, 64)
	u, ok := units[unit]
	if err != nil || !ok || v < 0 {
		return 0, fmt.Errorf("size %q: want a number with B, KiB, MB, GiB, Mbit ...", s)
	}
	return Size(v * u), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (s *Size) UnmarshalText(b []byte) error {
	v, err := ParseSize(string(b))
	*s = v
	return err
}

// MarshalText implements encoding.TextMarshaler.
func (s Size) MarshalText() ([]byte, error) { return []byte(strconv.FormatInt(int64(s), 10)), nil }

// UnmarshalYAML implements yaml.Unmarshaler.
func (s *Size) UnmarshalYAML(n *yaml.Node) error { return s.UnmarshalText([]byte(n.Value)) }

// UnmarshalJSON takes "20Mbit", or a number of bytes.
func (s *Size) UnmarshalJSON(b []byte) error {
	if str, err := strconv.Unquote(string(b)); err == nil {
		return s.UnmarshalText([]byte(str))
	}
	return s.UnmarshalText(b)
}
