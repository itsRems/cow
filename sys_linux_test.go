package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestUnits(t *testing.T) {
	service, timer := unitTexts(agentJobs[1], "/a $b/100%/cow", "t")
	for _, want := range []string{`ExecStart="/a $$b/100%%/cow" --repo "t" tick`, "Nice=10", "IOSchedulingClass=idle"} {
		if !strings.Contains(service, want) {
			t.Errorf("no %q in\n%s", want, service)
		}
	}
	if !strings.Contains(timer, "OnUnitInactiveSec=900") {
		t.Error(timer)
	}
	if _, err := exec.LookPath("systemd-analyze"); err == nil && os.Getenv("XDG_RUNTIME_DIR") != "" {
		service = strings.Replace(service, `"/a $$b/100%%/cow"`, "/bin/true", 1)
		write(tmp+"/cow-test.service", service)
		write(tmp+"/cow-test.timer", timer)
		sh(tmp, "systemd-analyze", "verify", "--user", tmp+"/cow-test.service", tmp+"/cow-test.timer")
	}
}

// On a disk without block sharing, cow says so before it builds anything, and full copies
// are only made when asked for.
func TestDiskWithoutSharing(t *testing.T) {
	if !allowFullCopies {
		check(repo.checkCloning())
		return
	}
	defer func() { allowFullCopies = true; noSharing.Store(true) }()
	allowFullCopies = false
	noSharing.Store(false)
	err := repo.checkCloning()
	if err == nil || !strings.Contains(err.Error(), "full_copies") {
		t.Fatal(err)
	}
	write(tmp+"/nosharing", "x")
	if err := cloneFile(tmp+"/nosharing", tmp+"/nosharing2"); !errors.Is(err, errNoSharing) {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp + "/nosharing2"); !os.IsNotExist(err) {
		t.Fatal("a refused clone left its file behind")
	}
}

// Sharing is what makes a worktree cheap: a clone holds nothing of its own until written to.
func TestClonesShareBlocks(t *testing.T) {
	if allowFullCopies {
		t.Skip("full copies")
	}
	big := strings.Repeat("0123456789abcdef", 1<<16) // 1 MB
	write(tmp+"/share/a", big)
	check(exec.Command("sync", "-f", tmp).Run())
	check(cloneFile(tmp+"/share", tmp+"/share2"))
	check(exec.Command("sync", "-f", tmp).Run())
	if n := privateBytes(repo.ctx, tmp+"/share2"); n != 0 {
		t.Fatalf("a fresh clone holds %d bytes of its own", n)
	}
	write(tmp+"/share2/a", big)
	check(exec.Command("sync", "-f", tmp).Run())
	if n := privateBytes(repo.ctx, tmp+"/share2"); n < 1<<20 {
		t.Fatalf("a rewritten file counts as %d bytes", n)
	}
}
