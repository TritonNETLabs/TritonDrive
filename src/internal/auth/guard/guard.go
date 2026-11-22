// Package guard counts wrong passwords and refuses guessing (ADR-0057).
//
// Two counts are kept, in memory, of the different wrong passwords tried
// within Window:
//
//   - per address (an IPv6 address by its /64): at Tries, the address is
//     blocked for Block, even with the right password;
//   - per account name, of tries from places the account doesn't know: at
//     Tries, the account refuses places it doesn't know for Protect. The
//     places it knows -- where it signed in before -- still get in, so the
//     real person isn't locked out by someone else's guessing.
//
// A password tried again doesn't count again: an app with an old saved
// password retries it often. While refused, a password not tried before
// keeps the refusal going for its whole time again, so a block lasts
// until Block after the last new guess. Names that don't exist are
// counted like ones that do, so the answer doesn't tell which exist.
// Nothing is kept across a restart.
package guard

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"net/netip"
	"slices"
	"sort"
	"sync"
	"time"
)

// The limits (ADR-0057).
const (
	// Tries is how many different wrong passwords within Window block an
	// address, or make an account refuse new places.
	Tries  = 10
	Window = 15 * time.Minute
	// Block is how long an address is refused.
	Block = time.Hour
	// Protect is how long an account refuses places it doesn't know.
	Protect = 15 * time.Minute
)

const (
	// keep is how many passwords tried are kept per address or account.
	keep = 64
	// maxCounts bounds the addresses, and the names, followed at once.
	maxCounts = 10000
	// recentSize is how many tries Recent keeps.
	recentSize = 100
)

// Attempt is one sign-in with a password.
type Attempt struct {
	// Addr is the client's address; the zero value when unknown, which is
	// counted for the account alone.
	Addr netip.Addr
	// Name is the account name typed, as it is looked up; "" for a
	// recovery key or passphrase, which is counted for the address alone.
	Name     string
	Protocol string
	Password string
}

// Refusal says why an attempt is refused, and for how long.
type Refusal struct {
	Wait time.Duration
	// Account says the account refuses new places; else the address is
	// blocked.
	Account bool
}

// Event is an address blocked, or an account starting to refuse new
// places.
type Event struct {
	Address  string // the address or network blocked; "" for an account
	Name     string // the account, or the last name tried from the address
	Protocol string
	Until    time.Time
}

// Try is a recent sign-in that went wrong.
type Try struct {
	Time     time.Time `json:"time"`
	Name     string    `json:"name"`
	Address  string    `json:"address"`
	Protocol string    `json:"protocol"`
	// Refused says it was refused before its password was checked; else
	// the password was wrong.
	Refused bool `json:"refused"`
}

// Blocked is an address refused.
type Blocked struct {
	Address  string    `json:"address"`
	Until    time.Time `json:"until"`
	Tries    int       `json:"tries"`
	Name     string    `json:"name"` // the last name tried
	Protocol string    `json:"protocol"`
}

// Protected is an account refusing places it doesn't know.
type Protected struct {
	Name  string    `json:"name"`
	Until time.Time `json:"until"`
	Tries int       `json:"tries"`
}

// Counts are a protocol's wrong passwords and refused sign-ins since the
// start.
type Counts struct{ Wrong, Refused uint64 }

type sum [16]byte

// count is one address's or name's wrong passwords.
type count struct {
	tried map[sum]time.Time // by when each was last tried
	until time.Time         // refused until; zero if not
	name  string            // the last name tried, for an address
	proto string
}

// Guard counts wrong passwords. It is safe for concurrent use.
type Guard struct {
	now func() time.Time
	// OnRefuse, if set, is told when an address is blocked or an account
	// starts refusing new places; called without the lock held.
	OnRefuse func(Event)

	key    [32]byte // keys the hashes of the passwords tried
	mu     sync.Mutex
	addrs  map[netip.Prefix]*count
	names  map[string]*count
	recent []Try
	counts map[string]*Counts
}

// New makes a guard; now replaces time.Now, for tests.
func New(now func() time.Time) *Guard {
	if now == nil {
		now = time.Now
	}
	g := &Guard{now: now, addrs: map[netip.Prefix]*count{}, names: map[string]*count{}, counts: map[string]*Counts{}}
	rand.Read(g.key[:])
	return g
}

// Place is what an address is counted and known by: itself for IPv4, its
// /64 for IPv6, where one machine often has many.
func Place(a netip.Addr) netip.Prefix {
	a = a.Unmap()
	if a.Is4() {
		return netip.PrefixFrom(a, 32)
	}
	p, _ := a.Prefix(64)
	return p
}

// Show writes a place for people: an IPv4 address alone.
func Show(p netip.Prefix) string {
	if p.Addr().Is4() && p.Bits() == 32 {
		return p.Addr().String()
	}
	return p.String()
}

// ParsePlace reads an address or a place as Show writes it.
func ParsePlace(s string) (netip.Prefix, bool) {
	if a, err := netip.ParseAddr(s); err == nil {
		return Place(a), true
	}
	if p, err := netip.ParsePrefix(s); err == nil {
		return Place(p.Addr()), true
	}
	return netip.Prefix{}, false
}

func (g *Guard) hash(name, password string) sum {
	m := hmac.New(sha256.New, g.key[:])
	m.Write([]byte(name))
	m.Write([]byte{0})
	m.Write([]byte(password))
	var s sum
	copy(s[:], m.Sum(nil))
	return s
}

// Check says whether an attempt may go on to have its password checked.
// known says whether the account knows the attempt's place; it is asked
// only while the account refuses new places.
func (g *Guard) Check(a Attempt, known func() bool) (Refusal, bool) {
	now := g.now()
	g.mu.Lock()
	if c := g.addr(a, false); c != nil && now.Before(c.until) {
		if c.add(g.hash(a.Name, a.Password), now) {
			c.until = now.Add(Block)
		}
		c.name, c.proto = a.Name, a.Protocol
		r := Refusal{Wait: c.until.Sub(now)}
		g.refused(a, now)
		g.mu.Unlock()
		return r, false
	}
	c := g.name(a, false)
	protected := c != nil && now.Before(c.until)
	g.mu.Unlock()
	if !protected || known() {
		return Refusal{}, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c = g.name(a, false); c == nil || !now.Before(c.until) {
		return Refusal{}, true // lifted meanwhile
	}
	if c.add(g.hash("", a.Password), now) {
		c.until = now.Add(Protect)
	}
	g.refused(a, now)
	return Refusal{Wait: c.until.Sub(now), Account: true}, false
}

// Failed records a wrong password. known says whether the account knows
// the attempt's place: tries from places it knows don't count against it.
func (g *Guard) Failed(a Attempt, known func() bool) {
	now := g.now()
	fromKnown := a.Name != "" && known()
	var events []Event
	g.mu.Lock()
	g.stats(a.Protocol).Wrong++
	g.remember(Try{Time: now, Name: a.Name, Address: g.show(a.Addr), Protocol: a.Protocol})
	if c := g.addr(a, true); c != nil {
		c.add(g.hash(a.Name, a.Password), now)
		c.name, c.proto = a.Name, a.Protocol
		if c.tries(now) >= Tries && !now.Before(c.until) {
			c.until = now.Add(Block)
			events = append(events, Event{Address: Show(Place(a.Addr)), Name: a.Name, Protocol: a.Protocol, Until: c.until})
		}
	}
	if a.Name != "" && !fromKnown {
		c := g.name(a, true)
		c.add(g.hash("", a.Password), now)
		if c.tries(now) >= Tries {
			if !now.Before(c.until) {
				events = append(events, Event{Name: a.Name, Protocol: a.Protocol, Until: now.Add(Protect)})
			}
			c.until = now.Add(Protect)
		}
	}
	g.mu.Unlock()
	if g.OnRefuse != nil {
		for _, e := range events {
			g.OnRefuse(e)
		}
	}
}

// Unblock forgets an address's wrong passwords, lifting its block. It
// says whether there were any.
func (g *Guard) Unblock(p netip.Prefix) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.addrs[p]
	delete(g.addrs, p)
	return ok
}

// Lift forgets an account's wrong passwords: it takes sign-ins from
// anywhere again. It says whether there were any.
func (g *Guard) Lift(name string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.names[name]
	delete(g.names, name)
	return ok
}

// Refusing lists the addresses blocked and the accounts refusing new
// places, soonest to lift last.
func (g *Guard) Refusing() ([]Blocked, []Protected) {
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	var bs []Blocked
	for p, c := range g.addrs {
		if now.Before(c.until) {
			bs = append(bs, Blocked{Address: Show(p), Until: c.until, Tries: len(c.tried), Name: c.name, Protocol: c.proto})
		}
	}
	var ps []Protected
	for n, c := range g.names {
		if now.Before(c.until) {
			ps = append(ps, Protected{Name: n, Until: c.until, Tries: len(c.tried)})
		}
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].Until.After(bs[j].Until) })
	sort.Slice(ps, func(i, j int) bool { return ps[i].Until.After(ps[j].Until) })
	return bs, ps
}

// Recent returns the latest sign-ins that went wrong, newest first.
func (g *Guard) Recent() []Try {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := slices.Clone(g.recent)
	slices.Reverse(out)
	return out
}

// Counts returns each protocol's wrong passwords and refused sign-ins
// since the start.
func (g *Guard) Counts() map[string]Counts {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]Counts, len(g.counts))
	for p, c := range g.counts {
		out[p] = *c
	}
	return out
}

func (g *Guard) stats(protocol string) *Counts {
	c := g.counts[protocol]
	if c == nil {
		c = &Counts{}
		g.counts[protocol] = c
	}
	return c
}

func (g *Guard) show(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}
	return a.Unmap().String()
}

func (g *Guard) refused(a Attempt, now time.Time) {
	g.stats(a.Protocol).Refused++
	g.remember(Try{Time: now, Name: a.Name, Address: g.show(a.Addr), Protocol: a.Protocol, Refused: true})
}

func (g *Guard) remember(t Try) {
	if len(g.recent) == recentSize {
		g.recent = slices.Delete(g.recent, 0, 1)
	}
	g.recent = append(g.recent, t)
}

// addr returns the attempt's address's count, made if create is set; nil if
// the address is unknown or has none.
func (g *Guard) addr(a Attempt, create bool) *count {
	if !a.Addr.IsValid() {
		return nil
	}
	return get(g.addrs, Place(a.Addr), create, g.now())
}

func (g *Guard) name(a Attempt, create bool) *count {
	if a.Name == "" {
		return nil
	}
	return get(g.names, a.Name, create, g.now())
}

// get returns a key's count, made if create is set; counts with nothing
// left in their window, and not refusing, are dropped when there are many.
func get[K comparable](m map[K]*count, k K, create bool, now time.Time) *count {
	if c := m[k]; c != nil {
		c.prune(now)
		return c
	}
	if !create {
		return nil
	}
	if len(m) >= maxCounts {
		for k, c := range m {
			if c.prune(now); len(c.tried) == 0 && !now.Before(c.until) {
				delete(m, k)
			}
		}
		for k, c := range m {
			if len(m) < maxCounts {
				break
			}
			if !now.Before(c.until) {
				delete(m, k)
			}
		}
	}
	c := &count{tried: map[sum]time.Time{}}
	m[k] = c
	return c
}

// add records a password tried; it says whether it is a new one.
func (c *count) add(s sum, now time.Time) bool {
	_, seen := c.tried[s]
	c.tried[s] = now
	if !seen && len(c.tried) > keep {
		var oldest sum
		var at time.Time
		for k, t := range c.tried {
			if at.IsZero() || t.Before(at) {
				oldest, at = k, t
			}
		}
		delete(c.tried, oldest)
	}
	return !seen
}

// tries is how many different passwords were tried within the window.
func (c *count) tries(now time.Time) int {
	c.prune(now)
	return len(c.tried)
}

// prune drops the passwords tried before the window.
func (c *count) prune(now time.Time) {
	for k, t := range c.tried {
		if now.Sub(t) >= Window {
			delete(c.tried, k)
		}
	}
}
