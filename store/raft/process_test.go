package raft

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

// TestMain doubles as the node program: the kill test runs this binary again.
func TestMain(m *testing.M) {
	if c := os.Getenv("RAFT_NODE"); c != "" {
		node(c)
		return
	}
	os.Exit(m.Run())
}

type nodeConfig struct {
	ID, Dir string
	Peers   map[string]string
}

type line struct {
	Ev   string // ack, lead, lost, state, fail
	N    int
	At   int64
	Term uint64
}

// node increments a counter whenever it leads and prints every acknowledged
// value. Told to stop, it prints the value it ends with.
func node(cfg string) {
	signal.Ignore(syscall.SIGXFSZ) // a full disk, see full
	var n nodeConfig
	if err := json.Unmarshal([]byte(cfg), &n); err != nil {
		panic(err)
	}
	c := Config{ID: n.ID, Peers: n.Peers, Dir: n.Dir, Heartbeat: 200 * time.Millisecond,
		SnapshotThreshold: 100, SnapshotInterval: 100 * time.Millisecond, TrailingLogs: 50}
	if dir := os.Getenv("RAFT_LOGS"); dir != "" { // to find out what went wrong
		f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%s-%d.log", n.ID, os.Getppid())), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		c.LogOutput = f
	}
	var mu sync.Mutex
	say := func(l line) {
		mu.Lock()
		l.At = time.Now().UnixNano()
		b, _ := json.Marshal(l)
		fmt.Println(string(b))
		mu.Unlock()
	}
	s, err := Open[V](c, store.StoreOptions[V]{})
	if err != nil {
		say(line{Ev: "fail " + err.Error()})
		os.Exit(1)
	}
	go func() {
		if s.Ready(context.Background()) == nil {
			say(line{Ev: "ready"})
		}
	}()
	quit := make(chan struct{})
	go func() { bufio.NewScanner(os.Stdin).Scan(); close(quit) }()
	bg := context.Background()
	go func() {
		for {
			lctx, err := s.Lead(bg)
			if err != nil {
				return
			}
			term := s.r.CurrentTerm()
			say(line{Ev: "lead", Term: term})
			for lctx.Err() == nil {
				select {
				case <-quit:
					return
				default:
				}
				n := 0
				err := s.Update(bg, func(tx store.Tx[V]) error {
					v, _, err := tx.Get("k", "n")
					if err != nil {
						return err
					}
					v.N++
					n = v.N
					_, err = tx.Set("k", "n", v)
					return err
				})
				if err == nil {
					say(line{Ev: "ack", N: n, Term: term})
				} else if !errors.Is(err, ErrNotLeader) && !errors.Is(err, ErrUncertain) {
					say(line{Ev: "fail " + err.Error()})
				}
			}
			say(line{Ev: "lost", Term: term})
		}
	}()
	go func() { // a read that Sync allowed must be up to date
		for {
			at := time.Now().UnixNano()
			var err error
			if os.Getenv("RAFT_NOSYNC") == "" {
				err = s.Sync(bg)
			}
			if err == nil {
				if v, _, err := s.Get(bg, "k", "n"); err == nil {
					say(line{Ev: "read", N: v.N, Term: uint64(at)})
				}
			}
			// So must one of an Update that changes nothing.
			at, n := time.Now().UnixNano(), 0
			if s.Update(bg, func(tx store.Tx[V]) error {
				v, _, err := tx.Get("k", "n")
				n = v.N
				return err
			}) == nil {
				say(line{Ev: "read", N: n, Term: uint64(at)})
			}
			time.Sleep(time.Millisecond)
		}
	}()
	<-quit
	time.Sleep(500 * time.Millisecond) // the last write, on whichever node leads
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	if err := s.Ready(ctx); err != nil {
		say(line{Ev: "fail " + err.Error()})
	}
	v, _, _ := s.Get(bg, "k", "n")
	say(line{Ev: "state", N: v.N})
	time.Sleep(3 * time.Second) // the others need this node to catch up
	_ = s.Close()
}

type proc struct {
	cmd   *exec.Cmd
	stop  func()
	done  chan struct{}
	ready chan struct{}
}

// full makes every write to a file fail, or work again.
func (p *proc) full(yes bool) error {
	limit := "unlimited:"
	if yes {
		limit = "0:"
	}
	return exec.Command("prlimit", "--pid", fmt.Sprint(p.cmd.Process.Pid), "--fsize="+limit).Run()
}

// Three processes over TCP with files, killed with SIGKILL and frozen with
// SIGSTOP at random. No acknowledged increment may be lost or given twice.
func TestKillAndFreeze(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	dir, peers := t.TempDir(), ports(t, 3)
	var mu sync.Mutex
	var lines []line
	start := func(id string) *proc {
		c, _ := json.Marshal(nodeConfig{ID: id, Peers: peers, Dir: filepath.Join(dir, id)})
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "RAFT_NODE="+string(c))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		in, _ := cmd.StdinPipe()
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		p := &proc{cmd: cmd, stop: func() { _, _ = in.Write([]byte("\n")) }, done: make(chan struct{}), ready: make(chan struct{})}
		go func() {
			defer close(p.done)
			for sc := bufio.NewScanner(out); sc.Scan(); {
				var l line
				if json.Unmarshal(sc.Bytes(), &l) == nil {
					if l.Ev == "ready" {
						close(p.ready)
						continue
					}
					mu.Lock()
					lines = append(lines, l)
					mu.Unlock()
				}
			}
			_ = cmd.Wait()
			if b := stderr.String(); b != "" && !strings.Contains(b, "file too large") {
				t.Errorf("%s: %.3000s", id, b)
			}
		}()
		return p
	}
	ids := []string{"n0", "n1", "n2"}
	ps := map[string]*proc{}
	for _, id := range ids {
		ps[id] = start(id)
	}
	kills, freezes, wipes, fulls, crashes := 0, 0, 0, 0, 0
	_, err := exec.LookPath("prlimit")
	canFill := err == nil
	for end := time.Now().Add(max(*chaosFor, 6*time.Second)); time.Now().Before(end); {
		time.Sleep(400*time.Millisecond + rand.N(800*time.Millisecond))
		n := 1
		if rand.IntN(4) == 0 {
			n = 3 // everything at once
		}
		rand.Shuffle(3, func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
		freeze := os.Getenv("RAFT_FREEZE") != "" // nothing else
		if !freeze && rand.IntN(5) == 0 {        // a lost disk: one at a time, so wait for its return
			wipes++
			id := ids[0]
			_ = ps[id].cmd.Process.Kill()
			<-ps[id].done
			if err := os.RemoveAll(filepath.Join(dir, id)); err != nil {
				t.Fatal(err)
			}
			ps[id] = start(id)
			select {
			case <-ps[id].ready:
			case <-time.After(20 * time.Second):
				mu.Lock()
				defer mu.Unlock()
				for _, l := range lines {
					if strings.HasPrefix(l.Ev, "fail") {
						t.Log(l.Ev)
					}
				}
				t.Fatalf("%s did not come back with a new disk; last: %+v", id, lines[max(0, len(lines)-5):])
			}
			continue
		}
		if canFill && !freeze && rand.IntN(4) == 0 { // full disks, for a moment
			fulls++
			for _, id := range ids[:n] {
				if err := ps[id].full(true); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(rand.N(1500 * time.Millisecond))
			for _, id := range ids[:n] {
				_ = ps[id].full(false) // fails if it is gone
			}
			time.Sleep(100 * time.Millisecond)
			for _, id := range ids[:n] {
				select {
				case <-ps[id].done: // could not save its vote
					crashes++
					ps[id] = start(id)
				default:
				}
			}
			continue
		}
		if freeze || rand.IntN(3) == 0 {
			freezes++
			_ = ps[ids[0]].cmd.Process.Signal(syscall.SIGSTOP)
			time.Sleep(300*time.Millisecond + rand.N(900*time.Millisecond))
			_ = ps[ids[0]].cmd.Process.Signal(syscall.SIGCONT)
			continue
		}
		for _, id := range ids[:n] {
			kills++
			_ = ps[id].cmd.Process.Kill()
			<-ps[id].done
		}
		for _, id := range ids[:n] {
			ps[id] = start(id)
		}
	}
	time.Sleep(3 * time.Second)
	for _, p := range ps {
		p.stop()
	}
	for _, p := range ps {
		<-p.done
	}
	var states []int
	acks := map[int]bool{}
	top := 0
	lost := map[uint64]int64{}
	var overlap time.Duration
	slices.SortFunc(lines, func(a, b line) int { return int(a.At - b.At) })
	reads, stale := 0, 0
	for _, l := range lines {
		if l.Ev != "read" {
			continue
		}
		reads++
		for _, a := range lines { // sorted by time
			if a.At >= int64(l.Term) {
				break
			}
			if a.Ev == "ack" && a.N > l.N {
				stale++
				break
			}
		}
	}
	if stale > 0 {
		t.Errorf("%d of %d reads were stale", stale, reads)
	}
	for _, l := range lines {
		switch l.Ev {
		case "read":
		case "ack":
			if acks[l.N] {
				t.Errorf("%d was acknowledged twice", l.N)
			}
			acks[l.N] = true
			top = max(top, l.N)
		case "lost":
			lost[l.Term] = l.At
		case "state":
			states = append(states, l.N)
		case "lead":
		default:
			t.Error(l.Ev)
		}
	}
	late := 0
	for _, l := range lines {
		if l.Ev != "lead" {
			continue
		}
		for tm, at := range lost {
			if tm < l.Term && at > l.At {
				late++
				overlap = max(overlap, time.Duration(at-l.At))
			}
		}
	}
	t.Logf("%d reads, %d kills, %d wipes, %d freezes, %d full disks with %d crashes, %d acks, highest %d, final %v; frozen leaders noticed late %d times, by at most %v",
		reads, kills, wipes, freezes, fulls, crashes, len(acks), top, states, late, overlap)
	if len(states) != 3 || states[0] != states[1] || states[1] != states[2] || states[0] < top {
		t.Errorf("final states %v, highest acknowledged %d", states, top)
	}
}
