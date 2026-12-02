package store

import (
	"bufio"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/graph"
)

// Crash tests run a child copy of this test binary that writes to the
// database and gets SIGKILLed. The parent then reopens the database and
// checks that it is intact and holds exactly one whole version.

const (
	envChild = "SAILOR_STORE_CRASH_CHILD"
	envDB    = "SAILOR_STORE_CRASH_DB"
)

// bigGraph is large enough that writing it takes a noticeable time, so a
// randomly timed kill often lands mid-transaction.
func bigGraph(owner, tag string, nFuncs int) graph.Subgraph {
	sg := graph.Subgraph{Owner: owner}
	sg.Nodes = append(sg.Nodes, graph.Node{ID: graph.PackageID(owner), Kind: graph.KindPackage, Name: "p", Package: owner, Owner: owner})
	for i := range nFuncs {
		id := graph.SymbolID(owner, fmt.Sprintf("F%s%d", tag, i))
		sg.Nodes = append(sg.Nodes, graph.Node{ID: id, Kind: graph.KindFunc, Name: fmt.Sprintf("F%s%d", tag, i),
			Package: owner, Doc: "marker" + tag + " function", Owner: owner})
		for j := range 5 {
			sg.Edges = append(sg.Edges, graph.Edge{Src: id, Dst: fmt.Sprintf("x#T%d", j), Kind: graph.EdgeCalls, Line: j, Owner: owner})
		}
	}
	return sg
}

// v1 is the committed baseline; v2 replaces it and adds a second owner.
func v1() Change {
	return Change{Root: root, Units: []Unit{{Meta: OwnerMeta{Owner: "m/p"}, Graph: bigGraph("m/p", "a", 200)}}}
}

func v2() Change {
	return Change{Root: root, Units: []Unit{
		{Meta: OwnerMeta{Owner: "m/p"}, Graph: bigGraph("m/p", "b", 3000)},
		{Meta: OwnerMeta{Owner: "m/q"}, Graph: bigGraph("m/q", "b", 3000)},
	}}
}

// TestMain-free child dispatch: when envChild is set this process is a
// crash child and the named mode runs instead of the test.
func runChildIfRequested(t *testing.T) bool {
	mode := os.Getenv(envChild)
	if mode == "" {
		return false
	}
	s, err := Open(ctx, os.Getenv(envDB))
	if err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	if mode == "hang-in-tx" {
		s.beforeCommit = func() {
			fmt.Println("IN_TX")
			select {} // wait to be killed with the transaction open
		}
	}
	ch := v2()
	fmt.Println("START")
	if err := s.Apply(ctx, ch); err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	fmt.Println("DONE")
	select {} // wait to be killed
}

func startChild(t *testing.T, db, mode string) (*exec.Cmd, *bufio.Scanner) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), envChild+"="+mode, envDB+"="+db)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, bufio.NewScanner(out)
}

func kill(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	_ = cmd.Process.Kill() // SIGKILL: no deferred cleanup, no graceful close
	_ = cmd.Wait()
}

// state reports which version the database holds: "v1", "v2", or a
// description of an inconsistent state.
func state(t *testing.T, db string) string {
	t.Helper()
	s, err := Open(ctx, db)
	if err != nil {
		return "open failed: " + err.Error()
	}
	defer s.Close()
	if err := s.Check(ctx); err != nil {
		return "check failed: " + err.Error()
	}
	st, err := s.Stats(ctx, root)
	if err != nil {
		return "stats failed: " + err.Error()
	}
	hitsA, errA := s.SearchFTS(ctx, root, `"markera"`, 1)
	hitsB, errB := s.SearchFTS(ctx, root, `"markerb"`, 1)
	if errA != nil || errB != nil {
		return fmt.Sprintf("search failed: %v %v", errA, errB)
	}
	switch {
	case st == Stats{Owners: 1, Nodes: 201, Edges: 1000} && len(hitsA) == 1 && len(hitsB) == 0:
		return "v1"
	case st == Stats{Owners: 2, Nodes: 6002, Edges: 30000} && len(hitsA) == 0 && len(hitsB) == 1:
		return "v2"
	}
	return fmt.Sprintf("inconsistent: %+v markerA=%d markerB=%d", st, len(hitsA), len(hitsB))
}

func seed(t *testing.T) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "s.db")
	s, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	mustApply(t, s, v1())
	s.Close()
	return db
}

// Killed with the transaction open (all rows written, not committed): the
// database must come back intact at v1.
func TestCrashMidTransaction(t *testing.T) {
	if runChildIfRequested(t) {
		return
	}
	db := seed(t)
	cmd, sc := startChild(t, db, "hang-in-tx")
	var saw bool
	for sc.Scan() {
		if line := sc.Text(); line == "IN_TX" {
			saw = true
			break
		} else if strings.HasPrefix(line, "ERR") {
			kill(t, cmd)
			t.Fatalf("child: %s", line)
		}
	}
	kill(t, cmd)
	if !saw {
		t.Fatal("child never reached the open transaction")
	}
	if got := state(t, db); got != "v1" {
		t.Fatalf("after crash mid-transaction: %s", got)
	}
}

// Killed at random points while writing: every outcome must be exactly v1
// or exactly v2, never a mix, and the database must stay intact.
func TestCrashAtRandomPoints(t *testing.T) {
	if runChildIfRequested(t) {
		return
	}
	if testing.Short() {
		t.Skip("slow")
	}
	// Calibrate: time a full write so kills can be spread across it.
	write := func(db string) (*exec.Cmd, chan time.Duration) {
		cmd, sc := startChild(t, db, "write")
		res := make(chan time.Duration, 1)
		go func() {
			var start time.Time
			for sc.Scan() {
				switch line := sc.Text(); {
				case line == "START":
					start = time.Now()
					res <- 0 // signal: writing has begun
				case line == "DONE":
					res <- time.Since(start)
				case strings.HasPrefix(line, "ERR"):
					t.Errorf("child: %s", line)
				}
			}
			close(res)
		}()
		return cmd, res
	}
	cmd, res := write(seed(t))
	<-res
	writeTime := <-res
	kill(t, cmd)
	if writeTime <= 0 {
		t.Fatal("calibration run did not finish")
	}
	t.Logf("full write takes %v", writeTime)

	outcomes := map[string]int{}
	for i := range 12 {
		db := seed(t)
		cmd, res := write(db)
		<-res // writing has begun
		delay := time.Duration(rand.Int64N(int64(2 * writeTime)))
		time.Sleep(delay)
		kill(t, cmd)
		got := state(t, db)
		if got != "v1" && got != "v2" {
			t.Fatalf("run %d (kill %v into a %v write): %s", i, delay, writeTime, got)
		}
		outcomes[got]++
	}
	if outcomes["v1"] == 0 || outcomes["v2"] == 0 {
		t.Logf("note: kills did not cover both outcomes this run: %v", outcomes)
	}
	t.Logf("outcomes over random kills: %v", outcomes)
}
