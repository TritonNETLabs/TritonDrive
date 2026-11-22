package guard

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newGuard() (*Guard, *clock) {
	c := &clock{t: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
	return New(c.now), c
}
func never() bool              { return false }
func always() bool             { return true }
func addr(s string) netip.Addr { return netip.MustParseAddr(s) }
func at(a, name, pw string) Attempt {
	return Attempt{Addr: addr(a), Name: name, Protocol: "web", Password: pw}
}
func wrong(g *Guard, a Attempt)           { g.Failed(a, never) }
func allowed(g *Guard, a Attempt) bool    { _, ok := g.Check(a, never); return ok }
func refusal(g *Guard, a Attempt) Refusal { r, _ := g.Check(a, never); return r }

func TestAddressBlocked(t *testing.T) {
	g, c := newGuard()
	var events []Event
	g.OnRefuse = func(e Event) { events = append(events, e) }
	for i := range Tries - 1 {
		wrong(g, at("192.0.2.7", "alice", fmt.Sprint("guess", i)))
	}
	if !allowed(g, at("192.0.2.7", "alice", "right")) {
		t.Fatalf("blocked after %d wrong passwords", Tries-1)
	}
	wrong(g, at("192.0.2.7", "alice", "guess last"))
	if allowed(g, at("192.0.2.7", "alice", "right")) {
		t.Fatalf("not blocked after %d wrong passwords", Tries)
	}
	if r := refusal(g, at("192.0.2.7", "bob", "right")); r.Account || r.Wait != Block {
		t.Errorf("refusal = %+v; want the address blocked for %v", r, Block)
	}
	// Elsewhere, alice gets in where she signed in before: the guesses
	// came from a place she doesn't know, so they count against her
	// account too.
	if _, ok := g.Check(at("192.0.2.8", "alice", "right"), always); !ok {
		t.Error("another address was blocked too")
	}
	if allowed(g, at("192.0.2.8", "alice", "right")) {
		t.Error("alice's account takes new places")
	}
	if len(events) != 2 || events[0].Address != "192.0.2.7" || events[0].Name != "alice" || !events[0].Until.Equal(c.t.Add(Block)) ||
		events[1].Address != "" || events[1].Name != "alice" || !events[1].Until.Equal(c.t.Add(Protect)) {
		t.Errorf("events = %+v; want the address blocked, then alice's account", events)
	}
	bs, ps := g.Refusing()
	if len(bs) != 1 || bs[0].Address != "192.0.2.7" || len(ps) != 1 || ps[0].Name != "alice" {
		t.Errorf("Refusing = %+v, %+v", bs, ps)
	}
}

func TestSamePasswordCountsOnce(t *testing.T) {
	g, _ := newGuard()
	for range 50 {
		wrong(g, at("192.0.2.7", "alice", "old saved password"))
	}
	if !allowed(g, at("192.0.2.7", "alice", "right")) {
		t.Fatal("an old password retried blocked its address")
	}
	// The same password for another name is another guess.
	for i := range Tries - 1 {
		wrong(g, at("192.0.2.7", fmt.Sprint("user", i), "old saved password"))
	}
	if allowed(g, at("192.0.2.7", "alice", "right")) {
		t.Fatal("one password tried for many names didn't block the address")
	}
}

func TestBlockLastsWhileNewGuessesCome(t *testing.T) {
	g, c := newGuard()
	for i := range Tries {
		wrong(g, at("192.0.2.7", "alice", fmt.Sprint("guess", i)))
	}
	c.add(10 * time.Minute)
	// A password tried before doesn't keep the block going.
	if r := refusal(g, at("192.0.2.7", "alice", "guess3")); r.Wait != 50*time.Minute {
		t.Fatalf("after an old guess, wait %v; want 50m", r.Wait)
	}
	// A new one does.
	if r := refusal(g, at("192.0.2.7", "alice", "new guess")); r.Wait != Block {
		t.Fatalf("after a new guess, wait %v; want %v", r.Wait, Block)
	}
	c.add(Block)
	if !allowed(g, at("192.0.2.7", "alice", "right")) {
		t.Fatal("still blocked an hour after the last new guess")
	}
	// Counting starts again.
	wrong(g, at("192.0.2.7", "alice", "one more"))
	if !allowed(g, at("192.0.2.7", "alice", "right")) {
		t.Fatal("one wrong password after a block blocked it again")
	}
}

func TestWindow(t *testing.T) {
	g, c := newGuard()
	for i := range Tries - 1 {
		wrong(g, at("192.0.2.7", "alice", fmt.Sprint("guess", i)))
	}
	c.add(Window)
	wrong(g, at("192.0.2.7", "alice", "late guess"))
	if !allowed(g, at("192.0.2.7", "alice", "right")) {
		t.Fatal("tries older than the window counted")
	}
}

func TestIPv6ByItsNetwork(t *testing.T) {
	g, _ := newGuard()
	for i := range Tries {
		wrong(g, at(fmt.Sprintf("2001:db8:1:2::%x", i+1), "alice", fmt.Sprint("guess", i)))
	}
	if allowed(g, at("2001:db8:1:2:ffff::1", "alice", "right")) {
		t.Error("an address in the same /64 wasn't blocked")
	}
	if _, ok := g.Check(at("2001:db8:1:3::1", "alice", "right"), always); !ok {
		t.Error("another /64 was blocked")
	}
	bs, _ := g.Refusing()
	if len(bs) != 1 || bs[0].Address != "2001:db8:1:2::/64" {
		t.Errorf("blocked = %+v; want 2001:db8:1:2::/64", bs)
	}
	if p, ok := ParsePlace("::ffff:192.0.2.7"); !ok || Show(p) != "192.0.2.7" {
		t.Errorf("a mapped IPv4 address is %v", p)
	}
}

func TestAccountRefusesNewPlaces(t *testing.T) {
	g, c := newGuard()
	var events []Event
	g.OnRefuse = func(e Event) { events = append(events, e) }
	// One guess from each of many addresses: none is blocked.
	for i := range Tries {
		wrong(g, at(fmt.Sprintf("198.51.100.%d", i+1), "alice", fmt.Sprint("guess", i)))
	}
	r, ok := g.Check(at("203.0.113.9", "alice", "right"), never)
	if ok || !r.Account || r.Wait != Protect {
		t.Fatalf("a new place: %+v, %v; want refused for the account, %v", r, ok, Protect)
	}
	if _, ok := g.Check(at("203.0.113.9", "alice", "right"), always); !ok {
		t.Fatal("a place the account knows was refused")
	}
	if !allowed(g, at("203.0.113.9", "bob", "right")) {
		t.Fatal("another account was refused")
	}
	if len(events) != 1 || events[0].Name != "alice" || events[0].Address != "" {
		t.Errorf("events = %+v; want one, the account", events)
	}
	// Wrong passwords from places it knows don't count.
	g.Lift("alice")
	for i := range 2 * Tries {
		g.Failed(at("203.0.113.9", "alice", fmt.Sprint("typo", i%Tries)), always)
	}
	if _, ps := g.Refusing(); len(ps) != 0 {
		t.Fatalf("typos where the account signs in refused new places: %+v", ps)
	}
	// Names that don't exist are counted the same.
	for i := range Tries {
		wrong(g, at(fmt.Sprintf("198.51.100.%d", i+1), "nobody", fmt.Sprint("guess", i)))
	}
	if r := refusal(g, at("203.0.113.10", "nobody", "x")); !r.Account {
		t.Fatal("a name that doesn't exist wasn't refused like one that does")
	}
	c.add(Protect)
	if !allowed(g, at("203.0.113.10", "nobody", "x")) {
		t.Fatal("still refused after the guessing stopped")
	}
}

func TestRecoverySecretCountsForTheAddress(t *testing.T) {
	g, _ := newGuard()
	for i := range Tries {
		wrong(g, Attempt{Addr: addr("192.0.2.7"), Protocol: "web", Password: fmt.Sprint("passphrase", i)})
	}
	if allowed(g, Attempt{Addr: addr("192.0.2.7"), Protocol: "web", Password: "right"}) {
		t.Fatal("guessing recovery passphrases didn't block the address")
	}
	if _, ps := g.Refusing(); len(ps) != 0 {
		t.Fatalf("an account refuses: %+v", ps)
	}
}

func TestUnknownAddressCountsForTheAccount(t *testing.T) {
	g, _ := newGuard()
	for i := range Tries {
		wrong(g, Attempt{Name: "alice", Protocol: "web", Password: fmt.Sprint("guess", i)})
	}
	if r := refusal(g, Attempt{Name: "alice", Protocol: "web", Password: "right"}); !r.Account {
		t.Fatal("tries from nowhere known didn't count for the account")
	}
}

func TestUnblockAndLift(t *testing.T) {
	g, _ := newGuard()
	for i := range Tries {
		wrong(g, at("192.0.2.7", "alice", fmt.Sprint("guess", i)))
	}
	p, _ := ParsePlace("192.0.2.7")
	if !g.Unblock(p) || !allowed(g, at("192.0.2.7", "bob", "right")) {
		t.Fatal("Unblock didn't lift the block")
	}
	// Its count is gone too.
	wrong(g, at("192.0.2.7", "alice", "one more"))
	if !allowed(g, at("192.0.2.7", "bob", "right")) {
		t.Fatal("blocked again by one more")
	}
	if _, ps := g.Refusing(); len(ps) != 1 || !g.Lift("alice") {
		t.Fatalf("protected = %+v; want alice, and Lift to find her", ps)
	}
	if _, ps := g.Refusing(); len(ps) != 0 {
		t.Fatal("Lift left alice refusing")
	}
	if g.Unblock(p) && g.Unblock(p) {
		t.Error("Unblock found an address twice")
	}
}

func TestRecentAndCounts(t *testing.T) {
	g, _ := newGuard()
	for i := range Tries {
		wrong(g, at("192.0.2.7", "alice", fmt.Sprint("guess", i)))
	}
	refusal(g, Attempt{Addr: addr("192.0.2.7"), Name: "alice", Protocol: "webdav", Password: "x"})
	rec := g.Recent()
	if len(rec) != Tries+1 || !rec[0].Refused || rec[0].Protocol != "webdav" || rec[1].Refused || rec[1].Address != "192.0.2.7" {
		t.Errorf("Recent = %+v", rec)
	}
	for i := range recentSize {
		wrong(g, at("192.0.2.8", "bob", fmt.Sprint(i)))
	}
	if n := len(g.Recent()); n != recentSize {
		t.Errorf("%d recent; want %d", n, recentSize)
	}
	cs := g.Counts()
	if cs["web"].Wrong != Tries+recentSize || cs["webdav"].Refused != 1 {
		t.Errorf("Counts = %+v", cs)
	}
}

func TestManyAddresses(t *testing.T) {
	g, _ := newGuard()
	for i := range maxCounts + 100 {
		wrong(g, Attempt{Addr: netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), Protocol: "sftp", Password: "x"})
	}
	g.mu.Lock()
	n := len(g.addrs)
	g.mu.Unlock()
	if n > maxCounts {
		t.Fatalf("%d addresses followed; at most %d", n, maxCounts)
	}
}
