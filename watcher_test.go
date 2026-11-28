package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

const ipsTmpl = "{{range .AllIPs}}{{.}}\n{{end}}"

type testEnv struct {
	Dir, OutputPath, CmdLog, FailMarker string
	watchStarted                        chan struct{}
	logs                                *syncBuffer
}

// syncBuffer collects watcher logs: tests wait on log lines and dump them on failure.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newTestWatcher builds a Watcher backed by a fake clientset, with output, template
// and a logging command script under t.TempDir().
func newTestWatcher(t *testing.T, cfg Config, tmpl string, nodes ...*corev1.Node) (*Watcher, *fake.Clientset, testEnv) {
	t.Helper()
	dir := t.TempDir()
	env := testEnv{
		Dir:          dir,
		OutputPath:   filepath.Join(dir, "output"),
		CmdLog:       filepath.Join(dir, "cmd.log"),
		FailMarker:   filepath.Join(dir, "fail"),
		watchStarted: make(chan struct{}),
		logs:         &syncBuffer{},
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("watcher logs:\n%s", env.logs)
		}
	})
	cfg.OutputPath = env.OutputPath
	cfg.TemplatePath = filepath.Join(dir, "template.tmpl")
	cfg.Command = filepath.Join(dir, "cmd.sh")
	if err := os.WriteFile(cfg.TemplatePath, []byte(tmpl), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\necho \"$1\" >> %s\n[ ! -f %s ]\n", env.CmdLog, env.FailMarker)
	if err := os.WriteFile(cfg.Command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	parsed, err := template.ParseFiles(cfg.TemplatePath)
	if err != nil {
		t.Fatal(err)
	}

	objs := make([]runtime.Object, 0, len(nodes))
	for _, n := range nodes {
		objs = append(objs, n)
	}
	cs := fake.NewClientset(objs...)
	// The fake informer can miss objects created between its List and Watch;
	// signal when the watch is registered so tests mutate only after that.
	var once sync.Once
	cs.PrependWatchReactor("*", func(action k8stesting.Action) (bool, watch.Interface, error) {
		w, err := cs.Tracker().Watch(action.GetResource(), action.GetNamespace())
		if err != nil {
			return false, nil, err
		}
		once.Do(func() { close(env.watchStarted) })
		return true, w, nil
	})

	w := &Watcher{
		config:         &cfg,
		client:         cs,
		logger:         slog.New(slog.NewTextHandler(env.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		nodeIPs:        make(map[string]string),
		tmpl:           parsed,
		commandTimeout: time.Minute,
		syncTimeout:    time.Minute,
	}
	return w, cs, env
}

// startWatcher runs w.Run until the test ends; returns once the informer watch is
// registered and the cache has synced.
func startWatcher(t *testing.T, w *Watcher, env testEnv) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := w.Run(ctx); err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-env.watchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("informer watch not started")
	}
	eventually(t, wait, func() bool { return strings.Contains(env.logs.String(), "Cache synced") }, "cache synced")
}

func fakeNode(name, externalIP string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}}
	if externalIP != "" {
		n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: externalIP})
	}
	return n
}

func eventually(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s: %s", timeout, msg)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func cmdRuns(t *testing.T, env testEnv) int {
	t.Helper()
	data, err := os.ReadFile(env.CmdLog)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func readOutput(t *testing.T, env testEnv) string {
	t.Helper()
	data, err := os.ReadFile(env.OutputPath)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// delta returns how much a counter grew since this call; metrics are global.
func delta(c *prometheus.CounterVec, label string) func() float64 {
	base := testutil.ToFloat64(c.WithLabelValues(label))
	return func() float64 { return testutil.ToFloat64(c.WithLabelValues(label)) - base }
}

func addNode(t *testing.T, cs *fake.Clientset, n *corev1.Node) {
	t.Helper()
	if _, err := cs.CoreV1().Nodes().Create(context.Background(), n, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func setIP(t *testing.T, cs *fake.Clientset, name, ip string) {
	t.Helper()
	ctx := context.Background()
	n, err := cs.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n.Status.Addresses = fakeNode(name, ip).Status.Addresses
	if _, err := cs.CoreV1().Nodes().UpdateStatus(ctx, n, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func setLabel(t *testing.T, cs *fake.Clientset, name, k, v string) {
	t.Helper()
	ctx := context.Background()
	n, err := cs.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n.Labels == nil {
		n.Labels = map[string]string{}
	}
	n.Labels[k] = v
	if _, err := cs.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func deleteNode(t *testing.T, cs *fake.Clientset, name string) {
	t.Helper()
	if err := cs.CoreV1().Nodes().Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}

// handled waits for the event handler that bumped an event counter to finish:
// counters are incremented under w.mu, so taking the lock waits out the render.
func handled(w *Watcher) {
	w.mu.Lock()
	defer w.mu.Unlock()
}

func defaultCfg() Config {
	return Config{MinNodeCount: 1, StaticIPs: []string{"198.51.100.1"}}
}

const wait = 5 * time.Second

func TestAddNodeRenders(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	startWatcher(t, w, env)

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 1 }, "command run once")
	out := readOutput(t, env)
	if !strings.Contains(out, "203.0.113.1") || !strings.Contains(out, "198.51.100.1") {
		t.Fatalf("output missing node or static IP: %q", out)
	}
}

func TestNodeWithoutExternalIPIgnored(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	startWatcher(t, w, env)
	adds := delta(nodeEventsTotal, "ADD")

	addNode(t, cs, fakeNode("n1", ""))
	eventually(t, wait, func() bool { return adds() == 1 }, "ADD event processed")
	handled(w)
	if out := readOutput(t, env); out != "" {
		t.Fatalf("expected no output, got %q", out)
	}
	if n := cmdRuns(t, env); n != 0 {
		t.Fatalf("expected 0 command runs, got %d", n)
	}
}

func TestIPChangeRerenders(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	startWatcher(t, w, env)

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 1 }, "first run")
	setIP(t, cs, "n1", "203.0.113.9")
	eventually(t, wait, func() bool {
		out := readOutput(t, env)
		return strings.Contains(out, "203.0.113.9") && !strings.Contains(out, "203.0.113.1\n") && cmdRuns(t, env) == 2
	}, "output has new IP only, command run twice")
}

func TestUnrelatedUpdateNoRender(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	startWatcher(t, w, env)

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 1 }, "first run")
	updates := delta(nodeEventsTotal, "UPDATE")
	setLabel(t, cs, "n1", "foo", "bar")
	eventually(t, wait, func() bool { return updates() >= 1 }, "UPDATE event processed")
	handled(w)
	if n := cmdRuns(t, env); n != 1 {
		t.Fatalf("expected 1 command run, got %d", n)
	}
}

func TestDeleteRerenders(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	startWatcher(t, w, env)

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	addNode(t, cs, fakeNode("n2", "203.0.113.2"))
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 2 }, "two runs")
	deleteNode(t, cs, "n2")
	eventually(t, wait, func() bool {
		return !strings.Contains(readOutput(t, env), "203.0.113.2") && cmdRuns(t, env) == 3
	}, "n2 removed, command run 3 times")
}

func TestMinNodeCountBlocksDelete(t *testing.T) {
	cfg := defaultCfg()
	cfg.MinNodeCount = 2
	w, cs, env := newTestWatcher(t, cfg, ipsTmpl)
	startWatcher(t, w, env)
	adds, deletes := delta(nodeEventsTotal, "ADD"), delta(nodeEventsTotal, "DELETE")

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	eventually(t, wait, func() bool { return adds() == 1 }, "first ADD")
	handled(w)
	if out := readOutput(t, env); out != "" {
		t.Fatalf("below min: expected no output, got %q", out)
	}

	addNode(t, cs, fakeNode("n2", "203.0.113.2"))
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 1 }, "render at min")
	before := readOutput(t, env)

	deleteNode(t, cs, "n2")
	eventually(t, wait, func() bool { return deletes() == 1 }, "DELETE processed")
	handled(w)
	if out := readOutput(t, env); out != before {
		t.Fatalf("below min: output changed to %q", out)
	}
	if n := cmdRuns(t, env); n != 1 {
		t.Fatalf("below min: expected 1 run, got %d", n)
	}

	// Re-adding the same IP restores the rendered state: nothing to do.
	addNode(t, cs, fakeNode("n2", "203.0.113.2"))
	eventually(t, wait, func() bool { return adds() == 3 }, "re-ADD processed")
	handled(w)
	if n := cmdRuns(t, env); n != 1 {
		t.Fatalf("re-add same IP: expected 1 run, got %d", n)
	}
}

func TestCommandFailureCounted(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	if err := os.WriteFile(env.FailMarker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	startWatcher(t, w, env)
	failures := delta(commandExecutionsTotal, "failure")

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	eventually(t, wait, func() bool { return failures() == 1 }, "command failure counted")
}

func TestTemplateErrorCounted(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), "{{.Missing}}")
	startWatcher(t, w, env)
	failures := delta(rendersTotal, "failure")

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	eventually(t, wait, func() bool { return failures() == 1 }, "render failure counted")
	if n := cmdRuns(t, env); n != 0 {
		t.Fatalf("expected 0 command runs, got %d", n)
	}
}

func TestDeleteTombstone(t *testing.T) {
	w, _, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	w.nodeIPs = map[string]string{"n1": "203.0.113.1", "n2": "203.0.113.2"}
	w.synced = true

	w.onDelete(cache.DeletedFinalStateUnknown{Key: "n1", Obj: fakeNode("n1", "203.0.113.1")})

	if _, ok := w.nodeIPs["n1"]; ok {
		t.Fatal("n1 still in state after tombstone delete")
	}
	out := readOutput(t, env)
	if !strings.Contains(out, "203.0.113.2") || strings.Contains(out, "203.0.113.1") {
		t.Fatalf("unexpected output %q", out)
	}
	if n := cmdRuns(t, env); n != 1 {
		t.Fatalf("expected 1 command run, got %d", n)
	}
}

func TestDeleteTombstoneNonNode(t *testing.T) {
	w, _, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	w.nodeIPs = map[string]string{"n1": "203.0.113.1", "n2": "203.0.113.2"}
	w.synced = true

	w.onDelete(cache.DeletedFinalStateUnknown{Key: "x", Obj: "junk"})
	w.onDelete(42)

	if len(w.nodeIPs) != 2 {
		t.Fatalf("state changed: %v", w.nodeIPs)
	}
	if n := cmdRuns(t, env); n != 0 {
		t.Fatalf("expected 0 command runs, got %d", n)
	}
}

func TestOutputSortedByNodeName(t *testing.T) {
	const want = "203.0.113.1\n203.0.113.2\n203.0.113.3\n198.51.100.1\n"
	for _, tc := range []struct{ tmpl, want string }{
		{ipsTmpl, want},
		{"{{range .Nodes}}{{.Name}} {{end}}", "a b c "},
	} {
		w, _, env := newTestWatcher(t, defaultCfg(), tc.tmpl)
		w.nodeIPs = map[string]string{"c": "203.0.113.3", "a": "203.0.113.1", "b": "203.0.113.2"}
		for i := 0; i < 10; i++ {
			w.currentHash = ""
			if err := w.renderAndExecute(); err != nil {
				t.Fatal(err)
			}
			if out := readOutput(t, env); out != tc.want {
				t.Fatalf("render %d: got %q, want %q", i, out, tc.want)
			}
		}
	}
}

func TestLostExternalIPDropped(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	startWatcher(t, w, env)

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	addNode(t, cs, fakeNode("n2", "203.0.113.2"))
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 2 }, "two runs")
	setIP(t, cs, "n2", "")
	eventually(t, wait, func() bool {
		out := readOutput(t, env)
		return !strings.Contains(out, "203.0.113.2") && strings.Contains(out, "203.0.113.1") && cmdRuns(t, env) == 3
	}, "n2 dropped from output, command run 3 times")
}

func TestLostExternalIPBlockedByMin(t *testing.T) {
	cfg := defaultCfg()
	cfg.MinNodeCount = 2
	w, cs, env := newTestWatcher(t, cfg, ipsTmpl)
	startWatcher(t, w, env)

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	addNode(t, cs, fakeNode("n2", "203.0.113.2"))
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 1 }, "render at min")
	updates := delta(nodeEventsTotal, "UPDATE")
	setIP(t, cs, "n2", "")
	eventually(t, wait, func() bool { return updates() >= 1 }, "UPDATE processed")
	handled(w)
	out := readOutput(t, env)
	if !strings.Contains(out, "203.0.113.1") || !strings.Contains(out, "203.0.113.2") {
		t.Fatalf("below min: output changed to %q", out)
	}
	if n := cmdRuns(t, env); n != 1 {
		t.Fatalf("below min: expected 1 run, got %d", n)
	}
}

func TestFailedCommandRetriedOnResync(t *testing.T) {
	cfg := defaultCfg()
	cfg.ResyncInterval = 1
	w, cs, env := newTestWatcher(t, cfg, ipsTmpl)
	if err := os.WriteFile(env.FailMarker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	startWatcher(t, w, env)
	failures, successes := delta(commandExecutionsTotal, "failure"), delta(commandExecutionsTotal, "success")

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	eventually(t, wait, func() bool { return failures() == 1 }, "first command fails")

	if err := os.Remove(env.FailMarker); err != nil {
		t.Fatal(err)
	}
	eventually(t, wait, func() bool { return successes() == 1 }, "command retried on resync without node change")

	runs, updates := cmdRuns(t, env), delta(nodeEventsTotal, "UPDATE")
	eventually(t, wait, func() bool { return updates() >= 2 }, "two more resyncs")
	handled(w)
	if n := cmdRuns(t, env); n != runs {
		t.Fatalf("command re-ran after success: %d runs, want %d", n, runs)
	}
}

func TestStartupRendersOnce(t *testing.T) {
	cfg := defaultCfg()
	cfg.MinNodeCount = 2
	adds := delta(nodeEventsTotal, "ADD")
	w, _, env := newTestWatcher(t, cfg, ipsTmpl,
		fakeNode("n1", "203.0.113.1"), fakeNode("n2", "203.0.113.2"), fakeNode("n3", "203.0.113.3"))
	startWatcher(t, w, env)

	eventually(t, wait, func() bool { return adds() == 3 && cmdRuns(t, env) >= 1 }, "startup events and first render")
	handled(w)
	if n := cmdRuns(t, env); n != 1 {
		t.Fatalf("expected 1 command run at startup, got %d", n)
	}
	out := readOutput(t, env)
	for _, ip := range []string{"203.0.113.1", "203.0.113.2", "203.0.113.3"} {
		if !strings.Contains(out, ip) {
			t.Fatalf("output missing %s: %q", ip, out)
		}
	}
}

func TestStartupFailedCommandRetried(t *testing.T) {
	cfg := defaultCfg()
	cfg.ResyncInterval = 1
	w, _, env := newTestWatcher(t, cfg, ipsTmpl, fakeNode("n1", "203.0.113.1"))
	if err := os.WriteFile(env.FailMarker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	failures, successes := delta(commandExecutionsTotal, "failure"), delta(commandExecutionsTotal, "success")
	startWatcher(t, w, env)

	eventually(t, wait, func() bool { return failures() == 1 }, "startup command fails")
	if err := os.Remove(env.FailMarker); err != nil {
		t.Fatal(err)
	}
	eventually(t, wait, func() bool { return successes() == 1 }, "startup command retried on resync")
}

func TestEventsAfterSyncStillRender(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl, fakeNode("n1", "203.0.113.1"))
	startWatcher(t, w, env)

	eventually(t, wait, func() bool { return cmdRuns(t, env) == 1 }, "startup render")
	addNode(t, cs, fakeNode("n2", "203.0.113.2"))
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 2 }, "render after sync")
}

func TestFailedCommandRetryThrottled(t *testing.T) {
	w, cs, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	w.retryInterval = time.Hour
	if err := os.WriteFile(env.FailMarker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	startWatcher(t, w, env)
	failures, updates := delta(commandExecutionsTotal, "failure"), delta(nodeEventsTotal, "UPDATE")

	addNode(t, cs, fakeNode("n1", "203.0.113.1"))
	eventually(t, wait, func() bool { return failures() == 1 }, "first command fails")
	for i := 0; i < 3; i++ {
		setLabel(t, cs, "n1", "burst", fmt.Sprint(i))
	}
	eventually(t, wait, func() bool { return updates() == 3 }, "UPDATE burst processed")
	handled(w)
	if n := cmdRuns(t, env); n != 1 {
		t.Fatalf("retry not throttled: %d command runs, want 1", n)
	}

	setIP(t, cs, "n1", "203.0.113.9")
	eventually(t, wait, func() bool { return cmdRuns(t, env) == 2 }, "real change renders despite throttle")
}

func TestInitialSyncDropsStaleState(t *testing.T) {
	w, _, env := newTestWatcher(t, defaultCfg(), ipsTmpl, fakeNode("n1", "203.0.113.1"))
	// A node whose ADD was handled before sync but which was deleted before
	// initialSync ran: it is in nodeIPs but no longer in the informer cache.
	w.nodeIPs["gone"] = "203.0.113.66"
	startWatcher(t, w, env)

	eventually(t, wait, func() bool { return cmdRuns(t, env) == 1 }, "startup render")
	if out := readOutput(t, env); strings.Contains(out, "203.0.113.66") {
		t.Fatalf("stale node rendered: %q", out)
	}
}

func TestFailedRenderKeepsPreviousOutput(t *testing.T) {
	w, _, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	if err := os.WriteFile(env.OutputPath, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Writes some IPs, then fails: a truncating write would leave a partial file.
	w.tmpl = template.Must(template.New("t").Parse(ipsTmpl + "{{.Missing}}"))
	w.nodeIPs = map[string]string{"n1": "203.0.113.1"}

	if err := w.renderAndExecute(); err == nil {
		t.Fatal("expected template error")
	}
	if out := readOutput(t, env); out != "old\n" {
		t.Fatalf("output changed on failed render: %q", out)
	}
	entries, _ := os.ReadDir(env.Dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestOutputReadableByOthers(t *testing.T) {
	w, _, env := newTestWatcher(t, defaultCfg(), ipsTmpl)
	w.nodeIPs = map[string]string{"n1": "203.0.113.1"}
	if err := w.renderAndExecute(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(env.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o044 != 0o044 {
		t.Fatalf("output mode %v not readable by group/others", fi.Mode().Perm())
	}
}

func TestHangingCommandTimesOut(t *testing.T) {
	w, _, _ := newTestWatcher(t, defaultCfg(), ipsTmpl)
	if err := os.WriteFile(w.config.Command, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.commandTimeout = 200 * time.Millisecond
	w.nodeIPs = map[string]string{"n1": "203.0.113.1"}
	failures := delta(commandExecutionsTotal, "failure")

	done := make(chan error, 1)
	go func() { done <- w.renderAndExecute() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected timeout error")
		}
	case <-time.After(wait):
		t.Fatal("command not stopped by timeout")
	}
	if failures() != 1 {
		t.Fatalf("timeout not counted as failure")
	}
}

func TestCacheSyncTimeout(t *testing.T) {
	w, cs, _ := newTestWatcher(t, defaultCfg(), ipsTmpl)
	w.syncTimeout = 300 * time.Millisecond
	cs.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("nodes is forbidden")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected sync error")
		}
	case <-time.After(wait):
		t.Fatal("Run still waiting for cache sync")
	}
}

func TestKubeconfigFallback(t *testing.T) {
	cfg := defaultCfg()
	cfg.TemplatePath = filepath.Join(t.TempDir(), "t.tmpl")
	if err := os.WriteFile(cfg.TemplatePath, []byte(ipsTmpl), 0o644); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KUBECONFIG", "")

	// No ~/.kube/config (as in a pod): must not fail on the missing file, so
	// client-go can fall back to the in-cluster ServiceAccount.
	if _, err := NewWatcher(&cfg, logger); err != nil && strings.Contains(err.Error(), ".kube") {
		t.Fatalf("missing ~/.kube/config blocked in-cluster fallback: %v", err)
	}

	// With ~/.kube/config present it is still used.
	kc := "apiVersion: v1\nkind: Config\nclusters: [{name: c, cluster: {server: 'https://203.0.113.10'}}]\n" +
		"users: [{name: u, user: {token: x}}]\ncontexts: [{name: x, context: {cluster: c, user: u}}]\ncurrent-context: x\n"
	if err := os.MkdirAll(filepath.Join(home, ".kube"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".kube", "config"), []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWatcher(&cfg, logger); err != nil {
		t.Fatalf("~/.kube/config not used: %v", err)
	}
}

func TestSetupLoggerLevels(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		level string
		want  slog.Level // lowest enabled level
	}{
		{"debug", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"error", slog.LevelError},
		{"", slog.LevelInfo},
		{"bogus", slog.LevelInfo},
	} {
		l := setupLogger(tc.level)
		if !l.Enabled(ctx, tc.want) || l.Enabled(ctx, tc.want-1) {
			t.Errorf("level %q: lowest enabled level is not %v", tc.level, tc.want)
		}
	}
}
