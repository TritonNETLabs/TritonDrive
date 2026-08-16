// Package cloudsim simulates the cloud accounts TritonDrive stores its blocks
// in, for the end-to-end bench (PLAN.md): several accounts of each kind at
// once, with conditions -- latency now; bandwidth, errors, throttling and
// outages later -- that can be changed while tests run, and data that can
// be damaged on demand.
//
// S3 accounts are an embedded versitygw (ADR-0032) over its own file-system
// backend: one gateway, each account a bucket and an access key, every
// object a plain file. Disk accounts are folders on a volume TritonDrive
// mounts too, for its folder provider. A control API reports the accounts
// and changes their conditions.
package cloudsim

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Kinds of account.
const (
	KindS3   = "s3"
	KindDisk = "disk"
)

// Topology is a bench's accounts, as a topology file gives them:
//
//	accounts:
//	  - kind: s3
//	    count: 3
//	    conditions: { latency: 40ms, jitter: 10ms }
//	  - kind: disk
//	    count: 2
type Topology struct {
	Accounts []Group `yaml:"accounts"`
}

// Group is a number of accounts of one kind, alike.
type Group struct {
	Kind       string     `yaml:"kind"`
	Count      int        `yaml:"count"`
	Conditions Conditions `yaml:"conditions"`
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
// TritonDrive needs to register it, its conditions, and what it has served.
type Account struct {
	Name string `json:"name"`
	Kind string `json:"kind"`

	// An S3 account's endpoint, region, bucket and keys.
	Endpoint  string `json:"endpoint,omitempty"`
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	AccessKey string `json:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`

	// A disk account's folder, as TritonDrive and cloudsim both see it.
	Path string `json:"path,omitempty"`

	Conditions Conditions `json:"conditions"`
	// Requests counts the requests the account has answered.
	Requests int64 `json:"requests"`
}

// Expand expands the topology into accounts named for their kind and
// number: s3-1, s3-2, disk-1. An S3 account's keys follow from its name, so
// they are the same at every start.
func (t Topology) Expand(s3Endpoint, disks string) ([]Account, error) {
	var out []Account
	n := map[string]int{}
	for _, g := range t.Accounts {
		if g.Count < 0 {
			return nil, fmt.Errorf("topology: %d %s accounts", g.Count, g.Kind)
		}
		count := max(g.Count, 1)
		for range count {
			n[g.Kind]++
			name := fmt.Sprintf("%s-%d", g.Kind, n[g.Kind])
			a := Account{Name: name, Kind: g.Kind, Conditions: g.Conditions}
			switch g.Kind {
			case KindS3:
				sum := sha256.Sum256([]byte("cloudsim/" + name))
				a.Endpoint, a.Region, a.Bucket = s3Endpoint, "us-east-1", "bench-"+name
				a.AccessKey = "SIM" + strings.ToUpper(strings.ReplaceAll(name, "-", ""))
				a.SecretKey = hex.EncodeToString(sum[:20])
			case KindDisk:
				a.Path = filepath.ToSlash(filepath.Join(disks, name))
			default:
				return nil, fmt.Errorf("topology: unknown kind %q (s3, disk)", g.Kind)
			}
			out = append(out, a)
		}
	}
	return out, nil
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
