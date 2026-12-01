//go:build e2e

// End-to-end tests: a real mount of modalfs (NFS on macOS, FUSE on Linux),
// backed by the fake Modal in internal/modalfake with a slow network, or by
// real Modal (see backend_test.go). They check what a user would see: the
// mount stays responsive while large files upload, and what lands on
// "Modal" is exactly what was written.
//
//	go test -tags e2e ./internal/e2e    (or: just test-e2e)
//
// modalfs runs as its own process (`modalfs run`, built with the race
// detector), as it does for users: a process must never do file I/O on a
// mount that it serves itself, or the kernel and the Go runtime can wait
// on each other forever. The fake (and the proxy, on live runs) still serve
// the mount from this process, so syncs here use fsync.File, never
// os.File.Sync (see internal/fsync). The tests check results through Modal's
// API.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/t41372/modalfs/internal/fsync"
	"github.com/t41372/modalfs/internal/modalapi"
	"github.com/t41372/modalfs/internal/modalfake"
)

const MiB = 1 << 20

// onCI is a GitHub-hosted runner. There the race-enabled tests, modalfs and
// the fake Modal share 3 CPUs and 7.5 GB, and with that little memory the
// macOS NFS client lets a long copy's writes through only in 30 s steps
// (docs/known-issues.md), so timing limits are looser. The exact limits hold
// on a developer's Mac, where these tests are meant to be run too.
var onCI = os.Getenv("CI") != ""

func ciOr[T any](ci, local T) T {
	if onCI {
		return ci
	}
	return local
}

// maxStall is the longest a listing or stat may take while the mount is busy.
// The macOS client gives up on the server after about a minute; users notice
// much sooner.
var maxStall = ciOr(15*time.Second, 2*time.Second)

// maxHeld is the longest a large copy's write, or a stat of the file being
// copied, may wait: on a runner the NFS client holds them back by itself, in
// 30 s steps, and real Modal's uplink from there is slower than the fake's.
var maxHeld = ciOr(90*time.Second, 45*time.Second)

var (
	buildOnce sync.Once
	binary    string
	buildErr  error
)

// modalfsBinary builds cmd/modalfs with the race detector, once per run.
func modalfsBinary(t *testing.T) string {
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mfs-bin-")
		if err != nil {
			buildErr = err
			return
		}
		binary = filepath.Join(dir, "modalfs")
		out, err := exec.Command("go", "build", "-race", "-o", binary, "../../cmd/modalfs").CombinedOutput()
		if err != nil {
			buildErr = &buildError{err, string(out)}
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return binary
}

type buildError struct {
	err error
	out string
}

func (e *buildError) Error() string { return e.err.Error() + ": " + e.out }

type env struct {
	t      *testing.T
	net    network
	client *modalapi.Client
	vol    modalapi.VolumeInfo
	mnt    string
	cache  string      // modalfs's cache directory: blocks, and changes not uploaded yet
	proc   *os.Process // modalfs run
	logs   *syncBuffer // what it logged

	argv, cmdEnv []string // how to start modalfs run again (see launch)
}

// setup mounts a fresh volume with `modalfs run`: on the fake, or on real
// Modal with MODALFS_E2E_PROFILE (see backend_test.go). before, if set,
// runs before the mount, to put files on "Modal" first. args are extra
// flags for modalfs run.
func setup(t *testing.T, opt modalfake.Options, args []string, before ...func(*modalapi.Client, string)) *env {
	t.Helper()
	bin := modalfsBinary(t)
	// Short paths: macOS limits NFS mount paths.
	root, err := os.MkdirTemp("", "mfs-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	b := startBackend(t, root, opt)
	for _, f := range before {
		f(b.client, b.vol.ID)
	}
	mnt := filepath.Join(root, "mnt")
	cache := filepath.Join(root, "cache")
	flags := append([]string{"run", "-cache-dir", cache, "-cache-size", "2G"}, b.flags...)
	e := &env{t: t, net: b.net, client: b.client, vol: b.vol, mnt: mnt, cache: cache,
		argv: append([]string{bin}, append(append(flags, args...), b.vol.Name, mnt)...), cmdEnv: append(os.Environ(), b.env...)}
	e.cmdEnv = append(e.cmdEnv, "MODALFS_HOME="+filepath.Join(root, "home"), "MODALFS_NO_KEYCHAIN=1")
	e.launch()
	return e
}

// launch starts modalfs run and waits for the mount. It's stopped (SIGINT,
// which commits what's pending) when the test ends.
func (e *env) launch() {
	t := e.t
	t.Helper()
	mnt := e.mnt
	cmd := exec.Command(e.argv[0], e.argv[1:]...)
	cmd.Env = e.cmdEnv
	var logs syncBuffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	e.logs = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	watchForStall(t, cmd, &logs, mnt)
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGINT) // commits what's pending, unmounts
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Minute):
			_ = forceUnmount(mnt)
			_ = cmd.Process.Kill()
			<-done
			t.Error("modalfs run didn't exit within 3 minutes of SIGINT")
		}
		out := logs.String()
		for _, line := range strings.Split(out, "\n") {
			if line != "" && !strings.Contains(line, "exclusive") {
				t.Log(line)
			}
		}
		if strings.Contains(out, "DATA RACE") || strings.Contains(out, "panic") {
			t.Error("modalfs reported a data race or a panic (see the log above)")
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for !mounted(mnt) {
		if time.Now().After(deadline) {
			t.Fatalf("not mounted after 30 s:\n%s", logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.proc = cmd.Process
}

// watchForStall handles a test that hangs in a call on the mount because
// modalfs stopped answering. go test's own timeout would kill everything
// without modalfs's side of the story, so after MODALFS_E2E_STALL (default
// 8m) this saves modalfs's goroutines (SIGQUIT) to a file and forces the
// mount off, which fails the stuck call. (It can't help if this process
// itself is frozen; see TestSyncWaitingOnServerDoesNotFreezeTests.)
func watchForStall(t *testing.T, cmd *exec.Cmd, logs *syncBuffer, mnt string, budget ...time.Duration) {
	after := ciOr(20*time.Minute, 8*time.Minute)
	if len(budget) != 0 {
		after = budget[0]
	}
	if v := os.Getenv("MODALFS_E2E_STALL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("MODALFS_E2E_STALL: %v", err)
		}
		after = d
	}
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	timer := time.AfterFunc(after, func() {
		_ = cmd.Process.Signal(syscall.SIGQUIT)
		time.Sleep(3 * time.Second)
		dump := filepath.Join(os.TempDir(), fmt.Sprintf("modalfs-stall-%s-%d.log", name, time.Now().Unix()))
		if err := os.WriteFile(dump, []byte(logs.String()), 0o644); err != nil {
			dump = err.Error()
		}
		_ = forceUnmount(mnt)
		fmt.Fprintf(os.Stderr, "%s: still running after %v; modalfs's goroutines are in %s\n", t.Name(), after, dump)
	})
	t.Cleanup(func() { timer.Stop() })
}

// crash kills modalfs run (SIGKILL: nothing pending is committed) and
// forces its mount off, for a test to launch it again.
func (e *env) crash() {
	e.t.Helper()
	if err := e.proc.Signal(syscall.SIGKILL); err != nil {
		e.t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if mounted(e.mnt) {
		if err := forceUnmount(e.mnt); err != nil {
			e.t.Fatal(err)
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func randomBytes(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// writeFile writes through the mount and makes sure it reached the server.
func (e *env) writeFile(name string, data []byte) {
	e.t.Helper()
	f, err := os.Create(filepath.Join(e.mnt, name))
	if err != nil {
		e.t.Fatal(err)
	}
	for off := 0; off < len(data); off += 4 * MiB {
		if _, err := f.Write(data[off:min(off+4*MiB, len(data))]); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := fsync.File(f); err != nil {
		e.t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		e.t.Fatal(err)
	}
}

// remote reads a file straight from Modal, bypassing modalfs's caches.
func (e *env) remote(name string) ([]byte, error) {
	ctx := context.Background()
	urls, size, err := e.client.BlockURLs(ctx, e.vol.ID, name, 0, 1<<30)
	if err != nil {
		return nil, err
	}
	var out []byte
	for i, u := range urls {
		n := min(size-int64(i)*modalapi.BlockSize, modalapi.BlockSize)
		b, err := e.client.Download(ctx, u, int(n))
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// waitRemote waits until Modal has exactly want under name. It downloads
// the file to compare only once its size is right: on a slow link a large
// file's download takes minutes, and one started just before the last
// commit would bring back the version before it.
func (e *env) waitRemote(name string, want []byte, timeout time.Duration) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		what := ""
		_, size, err := e.client.BlockURLs(context.Background(), e.vol.ID, name, 0, 1)
		if err == nil {
			what = fmt.Sprintf("%d bytes", size)
		}
		if err == nil && size == int64(len(want)) {
			var got []byte
			if got, err = e.remote(name); err == nil && sum(got) == sum(want) {
				return
			}
			what = "the right size but other bytes"
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s on Modal: %s (err %v), want %d bytes, after %v", name, what, err, len(want), timeout)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// waitUploading waits until a commit has sent at least one full block.
func (e *env) waitUploading(timeout time.Duration) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for e.net.Received() < modalapi.BlockSize {
		if time.Now().After(deadline) {
			e.t.Fatalf("no upload started within %v", timeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// probe lists the mount's root and stats a file every 200 ms, and reports
// the slowest answer when stopped. That's what Finder does all the time.
func (e *env) probe(stat string) func() time.Duration {
	var worst atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
			t0 := time.Now()
			_, _ = os.ReadDir(e.mnt)
			if stat != "" {
				_, _ = os.Stat(filepath.Join(e.mnt, stat))
			}
			if d := int64(time.Since(t0)); d > worst.Load() {
				worst.Store(d)
			}
		}
	}()
	return func() time.Duration {
		close(stop)
		wg.Wait()
		return time.Duration(worst.Load())
	}
}

// Copying a large file into the mount over a slow uplink: listings and
// stats keep answering while it uploads, and the upload is exact. This is
// the case that used to freeze the whole mount until macOS gave up on it.
//
// modalfs must answer every listing and stat at once. The app can still wait
// longer for a stat of the file being copied: the NFS client sends the
// file's writes before it asks for its size, and on a machine with little
// memory (a CI runner) it holds a long copy's writes back by itself for up
// to 30 s at a time, without sending modalfs anything.
func TestLargeCopyStaysResponsive(t *testing.T) {
	e := setup(t, modalfake.Options{UpBytesPerSec: 20 * MiB, Latency: 20 * time.Millisecond}, nil)
	data := randomBytes(t, 400*MiB)
	listing := e.probe("")
	stat := e.probe("big.bin")
	e.writeFile("big.bin", data)
	e.waitRemote("big.bin", data, 3*time.Minute)
	worst, worstStat := listing(), stat()
	t.Logf("slowest listing while uploading: %v; slowest listing and stat of the file: %v", worst, worstStat)
	if held := e.heldUp(); len(held) > 0 {
		t.Errorf("modalfs kept the client waiting while a file uploaded:\n%s", strings.Join(held, "\n"))
	}
	if worst > maxStall {
		t.Errorf("listing the mount took %v while a file uploaded (limit %v)", worst, maxStall)
	}
	if worstStat > maxHeld {
		t.Errorf("a stat of the file being copied took %v", worstStat)
	}
}

// heldUp is what modalfs logged about keeping the NFS client waiting longer
// than maxStall: a request other than a read or write that took that long,
// or reading requests stopped because every write slot was busy (see
// nfs.SlowLogger).
func (e *env) heldUp() []string {
	var out []string
	for _, line := range strings.Split(e.logs.String(), "\n") {
		slow := strings.Contains(line, `msg="slow NFS request"`) && !strings.Contains(line, "proc=Read ")
		if !slow && !strings.Contains(line, "NFS stopped reading") {
			continue
		}
		for _, f := range strings.Fields(line) {
			_, v, ok := strings.Cut(f, "took=")
			if !ok {
				_, v, ok = strings.Cut(f, "for=")
			}
			if d, err := time.ParseDuration(v); ok && err == nil && d > maxStall {
				out = append(out, line)
			}
		}
	}
	return out
}

// Writing to a file while its commit uploads: the commit sends one
// consistent version, and the next commit brings Modal up to date.
func TestWriteDuringCommit(t *testing.T) {
	e := setup(t, modalfake.Options{UpBytesPerSec: 10 * MiB}, nil)
	data := randomBytes(t, 160*MiB)
	e.writeFile("f.bin", data)
	e.waitUploading(30 * time.Second)

	// change a block the commit is sending, and grow the file
	f, err := os.OpenFile(filepath.Join(e.mnt, "f.bin"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	patch := randomBytes(t, 4096)
	if _, err := f.WriteAt(patch, 8*MiB+100); err != nil {
		t.Fatal(err)
	}
	more := randomBytes(t, 20*MiB+12345)
	if _, err := f.WriteAt(more, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := fsync.File(f); err != nil {
		t.Fatal(err)
	}
	f.Close()
	want := append(append([]byte{}, data...), more...)
	copy(want[8*MiB+100:], patch)

	// the local view is the new version at once
	local, err := os.ReadFile(filepath.Join(e.mnt, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if sum(local) != sum(want) {
		t.Fatal("reading through the mount during the commit returned the wrong content")
	}
	e.waitRemote("f.bin", want, 3*time.Minute)
}

// Deleting a file while it uploads must leave it absent on Modal, even if
// the commit finishes before the deletion takes effect.
func TestDeleteDuringCommit(t *testing.T) {
	const size = 24 * MiB
	const rate = 2 * MiB
	// Disable uploads ahead so the bytes counted here come from the commit.
	e := setup(t, modalfake.Options{UpBytesPerSec: rate}, []string{"-max-pending", "-1s"})
	e.writeFile("gone.bin", randomBytes(t, size))
	e.waitUploading(30 * time.Second)
	if uploaded := e.net.Received(); uploaded >= size {
		t.Fatalf("upload already finished before deletion (%d bytes transferred)", uploaded)
	}
	if err := os.Remove(filepath.Join(e.mnt, "gone.bin")); err != nil {
		t.Fatal(err)
	}
	// Give a commit that outlived the deletion time to publish its data.
	time.Sleep(15 * time.Second)
	if _, _, err := e.client.BlockURLs(context.Background(), e.vol.ID, "gone.bin", 0, 1); !modalapi.IsNotFound(err) {
		t.Fatalf("deleted file on Modal: want NotFound, got %v", err)
	}
}

// Renaming a file onto one that's uploading waits for that upload, then
// replaces it: nothing of the upload lands afterwards.
func TestRenameOntoFileDuringCommit(t *testing.T) {
	src := randomBytes(t, 1000)
	put := func(c *modalapi.Client, volID string) {
		_, err := c.Put(context.Background(), volID, []modalapi.PutFile{{
			Path: "new.bin", Size: int64(len(src)), Hashes: modalapi.HashBlocks(src),
			Block: func(int) ([]byte, error) { return src, nil },
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	e := setup(t, modalfake.Options{UpBytesPerSec: 4 * MiB}, nil, put)
	e.writeFile("old.bin", randomBytes(t, 24*MiB)) // too few blocks to upload ahead: its commit uploads them
	e.waitUploading(30 * time.Second)
	if err := os.Rename(filepath.Join(e.mnt, "new.bin"), filepath.Join(e.mnt, "old.bin")); err != nil {
		t.Fatal(err)
	}
	e.waitRemote("old.bin", src, time.Minute)
	if _, err := e.remote("new.bin"); err == nil {
		t.Fatal("the renamed file is still there under its old name")
	}
	time.Sleep(3 * time.Second)
	if got, err := e.remote("old.bin"); err != nil || sum(got) != sum(src) {
		t.Fatalf("after the rename, old.bin changed again: %d bytes (%v)", len(got), err)
	}
}

// A sync makes what was written durable, the file's length too. Zeros
// appended right after a change must survive a crash, though modalfs saves
// a growing file's length at most once a second and can't tell trailing
// zeros from a block's padding. So must a new empty file, which has no
// blocks at all: NFS creates a file for good when it answers.
func TestCrashKeepsSyncedZeros(t *testing.T) {
	e := setup(t, modalfake.Options{}, []string{"-write-back", "10m", "-max-pending", "-1s"})
	empty, err := os.Create(filepath.Join(e.mnt, "empty.bin"))
	if err != nil {
		t.Fatal(err)
	}
	empty.Close()
	f, err := os.Create(filepath.Join(e.mnt, "zeros.bin"))
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte{1}, make([]byte, 100)...)
	for _, part := range [][]byte{want[:1], want[1:]} {
		if _, err := f.Write(part); err != nil {
			t.Fatal(err)
		}
		if err := fsync.File(f); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	e.crash()
	e.launch()
	e.waitRemote("zeros.bin", want, time.Minute)
	e.waitRemote("empty.bin", nil, time.Minute)
}

// Reading a large remote file over a slow downlink streams it: the first
// bytes come quickly, the content is exact, and the mount stays responsive.
func TestStreamingRead(t *testing.T) {
	data := randomBytes(t, 320*MiB)
	put := func(c *modalapi.Client, volID string) {
		_, err := c.Put(context.Background(), volID, []modalapi.PutFile{{
			Path: "movie.mov", Size: int64(len(data)), Hashes: modalapi.HashBlocks(data),
			Block: func(i int) ([]byte, error) {
				return data[i*modalapi.BlockSize : min((i+1)*modalapi.BlockSize, len(data))], nil
			},
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	e := setup(t, modalfake.Options{DownBytesPerSec: 40 * MiB, Latency: 30 * time.Millisecond}, []string{"-read-ahead", "8"}, put)
	stop := e.probe("")
	f, err := os.Open(filepath.Join(e.mnt, "movie.mov"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	t0 := time.Now()
	first := make([]byte, 64<<10)
	if _, err := io.ReadFull(f, first); err != nil {
		t.Fatal(err)
	}
	ttfb := time.Since(t0)
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	took := time.Since(t0)
	worst := stop()
	t.Logf("first 64 KiB after %v; %d MiB in %v (%.1f MiB/s); slowest listing %v", ttfb, len(data)/MiB, took, float64(len(data))/MiB/took.Seconds(), worst)
	if sum(append(first, rest...)) != sum(data) {
		t.Fatal("read the wrong content")
	}
	if ttfb > ciOr(10*time.Second, 3*time.Second) {
		t.Errorf("first bytes took %v", ttfb)
	}
	if worst > maxStall {
		t.Errorf("the mount stalled for %v while a file was read (limit %v)", worst, maxStall)
	}
}

// Renaming a folder right after writing into it keeps the pending writes.
func TestRenameFolderWithPendingWrites(t *testing.T) {
	e := setup(t, modalfake.Options{}, nil)
	if err := os.Mkdir(filepath.Join(e.mnt, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := randomBytes(t, 3*MiB)
	e.writeFile("d/a.bin", data)
	if err := os.Rename(filepath.Join(e.mnt, "d"), filepath.Join(e.mnt, "d2")); err != nil {
		t.Fatal(err)
	}
	e.waitRemote("d2/a.bin", data, time.Minute)
	if _, err := e.remote("d/a.bin"); err == nil {
		t.Fatal("the old folder came back")
	}
}

// On a slow uplink a block can take minutes to upload, more so with others
// sharing the link. As long as bytes keep moving it isn't given up on: the
// file reaches Modal.
func TestSlowUplink(t *testing.T) {
	e := setup(t, modalfake.Options{UpBytesPerSec: 192 << 10}, []string{"-write-back", "1s"})
	data := randomBytes(t, 32*MiB)
	e.writeFile("slow.bin", data)
	e.waitRemote("slow.bin", data, 5*time.Minute)
}

// conflictCopies lists the conflict copies of name ("shared.bin" ->
// "shared.conflict-*.bin") at the top of the volume.
func (e *env) conflictCopies(stem string) []string {
	e.t.Helper()
	es, err := e.client.List(context.Background(), e.vol.ID, "", false)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, en := range es {
		if strings.HasPrefix(en.Path, stem+".conflict-") {
			out = append(out, en.Path)
		}
	}
	return out
}

// Someone else changes a file while a long write to it is committed in
// parts: every part after the conflict goes to the same conflict copy, which
// ends up holding all of ours. No partial copies are left beside it.
func TestConflictWhileStillWriting(t *testing.T) {
	original := randomBytes(t, 4*MiB)
	e := setup(t, modalfake.Options{UpBytesPerSec: 5 * MiB}, []string{"-write-back", "2s", "-max-pending", "2s"}, func(c *modalapi.Client, volID string) {
		putRemote(t, c, volID, "shared.bin", original)
	})
	time.Sleep(1100 * time.Millisecond) // Modal's mtimes are in seconds
	f, err := os.OpenFile(filepath.Join(e.mnt, "shared.bin"), os.O_RDWR|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	ours := randomBytes(t, 48*MiB)
	if _, err := f.Write(ours[:24*MiB]); err != nil {
		t.Fatal(err)
	}
	if err := fsync.File(f); err != nil {
		t.Fatal(err)
	}
	e.waitUploading(30 * time.Second) // the first part is on its way
	putRemote(t, e.client, e.vol.ID, "shared.bin", original)
	for off := 24 * MiB; off < len(ours); off += 4 * MiB { // keep writing past -max-pending
		if _, err := f.Write(ours[off : off+4*MiB]); err != nil {
			t.Fatal(err)
		}
		if err := fsync.File(f); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	var copies []string
	for {
		copies = e.conflictCopies("shared")
		if len(copies) == 1 {
			if got, err := e.remote(copies[0]); err == nil && sum(got) == sum(ours) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("conflict copies %v: want one holding all %d MiB written", copies, len(ours)/MiB)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if got, err := e.remote("shared.bin"); err != nil || sum(got) != sum(original) {
		t.Fatalf("the other writer's version was overwritten (err %v)", err)
	}
	if again := e.conflictCopies("shared"); len(again) != 1 {
		t.Fatalf("conflict copies %v after the write ended: want just %s", again, copies[0])
	}
}

// A file that keeps being written for longer than -max-pending is committed
// in parts while it's written, so a long copy is mostly uploaded by the time
// it ends instead of starting to upload then.
func TestUploadsWhileWriting(t *testing.T) {
	e := setup(t, modalfake.Options{}, []string{"-write-back", "2s", "-max-pending", "3s"})
	f, err := os.Create(filepath.Join(e.mnt, "long.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	for i := 0; i < 8; i++ { // ~8 s of writing, never idle for 2 s
		chunk := randomBytes(t, 8*MiB)
		data = append(data, chunk...)
		if _, err := f.Write(chunk); err != nil {
			t.Fatal(err)
		}
		if err := fsync.File(f); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
	}
	upBeforeClose := e.net.Received()
	f.Close()
	if upBeforeClose < 8*MiB {
		t.Errorf("only %d bytes were uploaded while the file was being written", upBeforeClose)
	}
	e.waitRemote("long.bin", data, time.Minute)
	t.Logf("%d of %d MiB were uploaded before the writer finished", upBeforeClose/MiB, len(data)/MiB)
	// The parts don't each get a sidecar, but the finished file does.
	deadline := time.Now().Add(30 * time.Second)
	for {
		raw, err := e.remote(".modalfs/manifests/long.bin.json")
		var sc struct {
			Size int64 `json:"size"`
		}
		if err == nil && json.Unmarshal(raw, &sc) == nil && sc.Size == int64(len(data)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no sidecar for the finished file (err %v, size %d)", err, sc.Size)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// A client that has never read a large file edits one block of it. The
// unchanged blocks' hashes come from the file's sidecar, so the rest of the
// file isn't downloaded to hash it, and Modal ends up with exactly the old
// file with that block changed.
func TestEditWithSidecar(t *testing.T) {
	data := randomBytes(t, 72*MiB) // 9 blocks, over -sidecar-min
	var mtime int64
	e := setup(t, modalfake.Options{}, []string{"-write-back", "2s"}, func(c *modalapi.Client, volID string) {
		putRemote(t, c, volID, "big.bin", data)
		mtime = remoteMtime(t, c, volID, "big.bin")
		sc := map[string]any{"v": 1, "path": "big.bin", "size": len(data), "mtime": mtime, "block_size": modalapi.BlockSize, "sha256": []string{}}
		for _, h := range modalapi.HashBlocks(data) {
			sc["sha256"] = append(sc["sha256"].([]string), hex.EncodeToString(h))
		}
		raw, _ := json.Marshal(sc)
		putRemote(t, c, volID, ".modalfs/manifests/big.bin.json", raw)
	})
	time.Sleep(1100 * time.Millisecond) // Modal's mtimes are in seconds
	before := e.net.Served()
	f, err := os.OpenFile(filepath.Join(e.mnt, "big.bin"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	patch := randomBytes(t, MiB)
	off := 4*modalapi.BlockSize + 100
	if _, err := f.WriteAt(patch, int64(off)); err != nil {
		t.Fatal(err)
	}
	if err := fsync.File(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for remoteMtime(t, e.client, e.vol.ID, "big.bin") == mtime {
		if time.Now().After(deadline) {
			t.Fatal("the edit wasn't committed")
		}
		time.Sleep(300 * time.Millisecond)
	}
	// Counted before reading the file back, which downloads it all.
	if got := e.net.Served() - before; got > 3*modalapi.BlockSize {
		t.Errorf("editing one block downloaded %d MiB; the sidecar should have saved reading the unchanged blocks", got/MiB)
	}
	want := bytes.Clone(data)
	copy(want[off:], patch)
	e.waitRemote("big.bin", want, time.Minute)
}

// remoteMtime is name's modification time on "Modal".
func remoteMtime(t *testing.T, c *modalapi.Client, volID, name string) int64 {
	t.Helper()
	es, err := c.List(context.Background(), volID, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range es {
		if en.Path == name {
			return en.Mtime
		}
	}
	t.Fatalf("%s isn't on Modal", name)
	return 0
}

// putRemote writes a file straight to "Modal", as a Modal Function would.
func putRemote(t *testing.T, c *modalapi.Client, volID, name string, data []byte) {
	t.Helper()
	_, err := c.Put(context.Background(), volID, []modalapi.PutFile{{
		Path: name, Size: int64(len(data)), Hashes: modalapi.HashBlocks(data),
		Block: func(i int) ([]byte, error) {
			return data[i*modalapi.BlockSize : min((i+1)*modalapi.BlockSize, len(data))], nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
}

// Someone else changes a file while modalfs uploads our version of it: their
// version stays, and ours is saved as a conflict copy.
func TestConflictDuringUpload(t *testing.T) {
	original := randomBytes(t, 4*MiB)
	e := setup(t, modalfake.Options{UpBytesPerSec: 5 * MiB}, nil, func(c *modalapi.Client, volID string) {
		putRemote(t, c, volID, "shared.bin", original)
	})
	ours := randomBytes(t, 40*MiB)
	time.Sleep(1100 * time.Millisecond) // Modal's mtimes are in seconds
	e.writeFile("shared.bin", ours)
	e.waitUploading(30 * time.Second)
	// Their version reuses blocks Modal already has, so it's committed at
	// once, in the middle of our upload (only its mtime differs).
	theirs := original
	putRemote(t, e.client, e.vol.ID, "shared.bin", theirs)

	deadline := time.Now().Add(2 * time.Minute)
	var copyName string
	for copyName == "" && time.Now().Before(deadline) {
		es, _ := e.client.List(context.Background(), e.vol.ID, "", false)
		for _, en := range es {
			if strings.HasPrefix(en.Path, "shared.conflict-") {
				copyName = en.Path
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	if copyName == "" {
		t.Fatal("no conflict copy was made")
	}
	e.waitRemote(copyName, ours, time.Minute)
	got, err := e.remote("shared.bin")
	if err != nil || sum(got) != sum(theirs) {
		t.Fatalf("the other writer's version was overwritten (err %v)", err)
	}
}

// Replacing a file on Modal must not lose a local edit or overwrite the
// replacement. Missing original blocks leave the edit set aside with a note;
// a commit that already captured the original can save a whole conflict copy.
func TestEditOfReplacedFileIsPreserved(t *testing.T) {
	// The commit starts when the test stops modalfs, surely after the
	// replacement is in.
	t.Run("on-exit", func(t *testing.T) { editReplacedFile(t, true) })
	// The background commit can start before the replacement on either
	// backend, capture the original's unchanged parts and save a conflict
	// copy instead. Both outcomes must preserve the exact edited bytes.
	t.Run("running", func(t *testing.T) { editReplacedFile(t, false) })
}

func editReplacedFile(t *testing.T, onExit bool) {
	var args []string
	if onExit {
		args = []string{"-write-back", "10m", "-max-pending", "10m"}
	}
	original := randomBytes(t, 64*MiB)
	e := setup(t, modalfake.Options{DownBytesPerSec: MiB}, args, func(c *modalapi.Client, volID string) {
		putRemote(t, c, volID, "data.bin", original)
	})
	// overwrite block 0 whole, so the edit itself doesn't need the old bytes
	edit := randomBytes(t, 8*MiB)
	f, err := os.OpenFile(filepath.Join(e.mnt, "data.bin"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(edit, 0); err != nil {
		t.Fatal(err)
	}
	if err := fsync.File(f); err != nil {
		t.Fatal(err)
	}
	f.Close()
	replacement := randomBytes(t, 3*MiB)
	putRemote(t, e.client, e.vol.ID, "data.bin", replacement)
	if onExit {
		if err := e.proc.Signal(syscall.SIGINT); err != nil { // commits what's pending
			t.Fatal(err)
		}
	}

	root := filepath.Dir(e.mnt)
	deadline := time.Now().Add(2 * time.Minute)
	var notes, copies []string
	for len(notes) == 0 && len(copies) == 0 && time.Now().Before(deadline) {
		notes, _ = filepath.Glob(filepath.Join(root, "cache", "*", "unsaved", "*", "README.txt"))
		if !onExit {
			copies = e.conflictCopies("data")
		}
		time.Sleep(300 * time.Millisecond)
	}
	switch {
	case len(notes) > 0:
		got, err := os.ReadFile(filepath.Join(filepath.Dir(notes[0]), "0"))
		if err != nil || !bytes.Equal(got, edit) {
			t.Fatalf("the set-aside block doesn't contain the edit (err %v)", err)
		}
	case len(copies) > 0:
		// ours whole: the edit on the original's unchanged parts
		e.waitRemote(copies[0], append(edit, original[8*MiB:]...), 2*time.Minute)
	default:
		t.Fatal("the edit was neither set aside nor saved as a conflict copy")
	}
	got, err := e.remote("data.bin")
	if err != nil || sum(got) != sum(replacement) {
		t.Fatalf("Modal's version was changed (err %v)", err)
	}
}

// A sync on the mount that has to wait for the server must not stop this
// whole process: the fake Modal and the proxy serve the mount from here.
// os.File.Sync does stop it on macOS (at the next GC, until the sync
// returns), which hung the suite now and then; tests sync with fsync.File.
func TestSyncWaitingOnServerDoesNotFreezeTests(t *testing.T) {
	e := setup(t, modalfake.Options{}, nil)
	f, err := os.Create(filepath.Join(e.mnt, "s.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(randomBytes(t, MiB)); err != nil {
		t.Fatal(err)
	}
	// Pause modalfs, and resume it from another process: if this one froze,
	// its own timers would too.
	resume := exec.Command("/bin/sh", "-c", fmt.Sprintf("sleep 4; kill -CONT %d", e.proc.Pid))
	if err := resume.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resume.Wait() })
	if err := e.proc.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	synced := make(chan error, 1)
	go func() { synced <- fsync.File(f) }()
	time.Sleep(500 * time.Millisecond) // let the sync start waiting
	t0 := time.Now()
	runtime.GC()
	if d := time.Since(t0); d > time.Second {
		t.Errorf("a GC took %v while a sync waited on the server: the whole process stopped", d.Round(time.Millisecond))
	}
	if err := <-synced; err != nil {
		t.Fatal(err)
	}
}

// A file that grows while it's being committed: the commit in flight holds
// the file's last block at its length then, and the next commit must hash
// that block again at its new length. Reusing the hash from before the
// growth would name a short block Modal already has, and the file would
// read as damaged (encrypted volumes can't even decrypt it).
func TestGrowthDuringCommit(t *testing.T) {
	e := setup(t, modalfake.Options{UpBytesPerSec: 4 * MiB, Latency: 20 * time.Millisecond}, []string{"-write-back", "1s"})
	first := append(randomBytes(t, modalapi.BlockSize), 'B') // two blocks; the second a byte long
	f, err := os.Create(filepath.Join(e.mnt, "grows.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(first); err != nil {
		t.Fatal(err)
	}
	if err := fsync.File(f); err != nil {
		t.Fatal(err)
	}
	// Once the commit's upload of the first block has begun, its hashes are
	// settled (a file of two blocks isn't uploaded ahead, so the first bytes
	// Modal gets are the commit's); now extend the file past the second
	// block, so that block, a byte long in the commit, becomes a whole one.
	for deadline := time.Now().Add(30 * time.Second); e.net.Received() == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no upload started within 30 s")
		}
	}
	if _, err := f.WriteAt([]byte("Z"), 2*modalapi.BlockSize+5); err != nil {
		t.Fatal(err)
	}
	if err := fsync.File(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, 2*modalapi.BlockSize+6)
	copy(want, first)
	want[len(want)-1] = 'Z'
	e.waitRemote("grows.bin", want, 2*time.Minute)
	if live() {
		return // Modal may serve a block without its trailing zeros: only the fake shows the block's stored length
	}
	ctx := context.Background()
	urls, _, err := e.client.BlockURLs(ctx, e.vol.ID, "grows.bin", 1, 1)
	if err != nil || len(urls) != 1 {
		t.Fatalf("block URLs: %v, %v", urls, err)
	}
	if _, served, err := e.client.DownloadBlock(ctx, urls[0], modalapi.BlockSize); err != nil || served != modalapi.BlockSize {
		t.Fatalf("the second block on Modal is %d bytes (%v), want a whole block: the commit named it at its length before the file grew", served, err)
	}
}
