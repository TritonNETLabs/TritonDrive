//go:build linux

package smb

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// shareList lists the shares a user is offered, as Explorer does, through
// the srvsvc pipe.
func (e *env) shareList(user string) (string, error) {
	out, err := exec.Command("smbclient", "-L", "//127.0.0.1", "-p", fmt.Sprint(e.port), "-U", user+"%"+e.pw[user],
		"-m", "SMB3", "--client-protection=encrypt").CombinedOutput()
	return string(out), err
}

// rpcclient runs rpcclient commands as a user, with SMB3 and encryption.
func (e *env) rpcclient(user, cmds string) (string, error) {
	out, err := exec.Command("rpcclient", "-p", fmt.Sprint(e.port), "-U", user+"%"+e.pw[user],
		"-m", "SMB3", "--client-protection=encrypt", "-c", cmds, "127.0.0.1").CombinedOutput()
	return string(out), err
}

// lists reports whether a share list names a share.
func lists(out, share string) bool {
	return regexp.MustCompile(`(?m)^\s+` + regexp.QuoteMeta(share) + `\s+Disk`).MatchString(out)
}

// TestSMBShareListAndNames: Samba's RPC servers answer (ADR-0027). People
// are offered the shares they may use and no others, shares added later
// too; names turn into the SIDs ACLs carry (TestSMBACLs) and back, as
// Windows' Security tab needs; and an RPC server that stops is started
// again.
func TestSMBShareListAndNames(t *testing.T) {
	e := newEnv(t, func(e *env) {
		e.dir.shares["bobs"] = map[string]bool{"bob": true}
		e.dir.groups = []adapter.SMBGroup{{Name: "staff", GID: staffGID, Members: []string{"alice"}}}
	})
	out, err := e.shareList("alice")
	if err != nil || !lists(out, "media") || lists(out, "bobs") {
		t.Fatalf("alice's share list: %v\n%s", err, out)
	}
	if out, err := e.shareList("bob"); err != nil || !lists(out, "media") || !lists(out, "bobs") {
		t.Fatalf("bob's share list: %v\n%s", err, out)
	}
	e.dir.change(func() { e.dir.shares["more"] = map[string]bool{"alice": false} })
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		out, err := e.shareList("alice")
		if err == nil && lists(out, "more") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a new share is not listed: %v\n%s", err, out)
		}
	}

	// alice is the machine's domain and RID 2 * uid + 1000, staff a Unix
	// group by its id: the SIDs Samba puts in ACLs.
	names := func() (alice string, out string, err error) {
		out, err = e.rpcclient("alice", "lookupnames td-alice tdg-staff")
		if m := regexp.MustCompile(`td-alice (S-1-5-21-\d+-\d+-\d+-201002) \(User: 1\)`).FindStringSubmatch(out); m != nil {
			alice = m[1]
		}
		return
	}
	alice, out, err := names()
	if err != nil || alice == "" || !strings.Contains(out, fmt.Sprintf("tdg-staff S-1-22-2-%d ", staffGID)) {
		t.Fatalf("lookupnames: %v\n%s", err, out)
	}
	out, err = e.rpcclient("alice", fmt.Sprintf("lookupsids %s S-1-22-2-%d", alice, staffGID))
	if err != nil || !strings.Contains(out, alice+` TRITONDRIVE\td-alice (1)`) ||
		!strings.Contains(out, fmt.Sprintf(`S-1-22-2-%d Unix Group\tdg-staff`, staffGID)) {
		t.Fatalf("lookupsids: %v\n%s", err, out)
	}

	var lsad *daemon
	for _, d := range e.srv.rpc {
		if d.name == "rpcd_lsad" {
			lsad = d
		}
	}
	lsad.mu.Lock()
	killed := lsad.proc
	lsad.mu.Unlock()
	syscall.Kill(-killed.cmd.Process.Pid, syscall.SIGKILL)
	<-killed.done
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		again, out, err := names()
		if err == nil && again == alice {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("names after lsad stopped: %v\n%s", err, out)
		}
	}
}
