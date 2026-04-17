package redundancy

import (
	"strings"
	"testing"
)

func TestProfileValidate(t *testing.T) {
	valid := []Profile{
		{Name: "r1", Scheme: SchemeReplica, Copies: 1},
		{Name: "r3", Scheme: SchemeReplica, Copies: 3, MinWrite: 2, SpreadBy: SpreadProvider},
		{Name: "rs", Scheme: SchemeReedSolomon, DataShards: 2, ParityShards: 1},
		{Name: "rs8", Scheme: SchemeReedSolomon, DataShards: 8, ParityShards: 2, MinWrite: 8, SpreadBy: SpreadAccount},
		{Name: "max", Scheme: SchemeReedSolomon, DataShards: 200, ParityShards: 56},
	}
	for _, p := range valid {
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", p.Name, err)
		}
	}

	invalid := map[string]struct {
		p    Profile
		want string
	}{
		"no name":            {Profile{Scheme: SchemeReplica, Copies: 1}, "no name"},
		"unknown scheme":     {Profile{Name: "x", Scheme: "raid5"}, "unknown scheme"},
		"zero copies":        {Profile{Name: "x", Scheme: SchemeReplica}, "copies >= 1"},
		"replica with rs":    {Profile{Name: "x", Scheme: SchemeReplica, Copies: 2, DataShards: 2}, "not \"replica\""},
		"rs no parity":       {Profile{Name: "x", Scheme: SchemeReedSolomon, DataShards: 2}, "parity >= 1"},
		"rs no data":         {Profile{Name: "x", Scheme: SchemeReedSolomon, ParityShards: 1}, "data >= 1"},
		"rs with copies":     {Profile{Name: "x", Scheme: SchemeReedSolomon, DataShards: 2, ParityShards: 1, Copies: 2}, "copies is for"},
		"too many shards":    {Profile{Name: "x", Scheme: SchemeReedSolomon, DataShards: 200, ParityShards: 57}, "exceeds"},
		"min_write too low":  {Profile{Name: "x", Scheme: SchemeReedSolomon, DataShards: 4, ParityShards: 2, MinWrite: 3}, "min_write 3"},
		"min_write too high": {Profile{Name: "x", Scheme: SchemeReplica, Copies: 2, MinWrite: 3}, "min_write 3"},
		"region":             {Profile{Name: "x", Scheme: SchemeReplica, Copies: 1, SpreadBy: "region"}, "not supported yet"},
		"bad spread":         {Profile{Name: "x", Scheme: SchemeReplica, Copies: 1, SpreadBy: "rack"}, "unknown spread_by"},
	}
	for name, tt := range invalid {
		err := tt.p.Validate()
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tt.want)
		}
	}
}

func TestProfileShardCounts(t *testing.T) {
	tests := []struct {
		p                   Profile
		total, need, quorum int
	}{
		{Profile{Scheme: SchemeReplica, Copies: 3}, 3, 1, 3},
		{Profile{Scheme: SchemeReplica, Copies: 3, MinWrite: 2}, 3, 1, 2},
		{Profile{Scheme: SchemeReedSolomon, DataShards: 8, ParityShards: 2}, 10, 8, 10},
		{Profile{Scheme: SchemeReedSolomon, DataShards: 2, ParityShards: 1, MinWrite: 2}, 3, 2, 2},
	}
	for _, tt := range tests {
		if tt.p.TotalShards() != tt.total || tt.p.RequiredShards() != tt.need || tt.p.WriteQuorum() != tt.quorum {
			t.Errorf("%+v: total=%d need=%d quorum=%d, want %d %d %d", tt.p,
				tt.p.TotalShards(), tt.p.RequiredShards(), tt.p.WriteQuorum(), tt.total, tt.need, tt.quorum)
		}
	}
}

func TestDomainKey(t *testing.T) {
	acct := Profile{SpreadBy: SpreadAccount}
	prov := Profile{SpreadBy: SpreadProvider}
	dflt := Profile{}
	for _, tt := range []struct {
		domain, account, provider string
	}{
		{"google/acct-a", "google/acct-a", "google"},
		{"google/acct-b", "google/acct-b", "google"},
		{"cloudflare", "cloudflare", "cloudflare"},
		{"aws/us-east-1/x", "aws/us-east-1/x", "aws"},
	} {
		if got := acct.domainKey(tt.domain); got != tt.account {
			t.Errorf("account key of %q = %q", tt.domain, got)
		}
		if got := dflt.domainKey(tt.domain); got != tt.account {
			t.Errorf("default key of %q = %q, want account granularity", tt.domain, got)
		}
		if got := prov.domainKey(tt.domain); got != tt.provider {
			t.Errorf("provider key of %q = %q", tt.domain, got)
		}
	}
}
