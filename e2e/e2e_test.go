//go:build e2e

// Package e2e runs the built watcher binary against a kind cluster.
// Run via `make e2e`.
package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/retry"
)

const (
	ipsTmpl   = "{{range .AllIPs}}{{.}}\n{{end}}"
	staticIP  = "198.51.100.1"
	nodeLabel = "e2e"
	wait      = 30 * time.Second
)

type env struct {
	dir, binary, metricsAddr string
	cs                       kubernetes.Interface
}

func setup(t *testing.T) *env {
	t.Helper()
	kubeconfig, binary := os.Getenv("E2E_KUBECONFIG"), os.Getenv("E2E_BINARY")
	if kubeconfig == "" || binary == "" {
		t.Skip("E2E_KUBECONFIG/E2E_BINARY not set; run make e2e")
	}
	adminCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	cs := kubernetes.NewForConfigOrDie(adminCfg)

	// The local cluster is reused between runs: remove leftovers first.
	cleanupNodes(t, cs)
	t.Cleanup(func() { cleanupNodes(t, cs) })

	e := &env{dir: t.TempDir(), binary: binary, metricsAddr: freeAddr(t), cs: cs}
	config := fmt.Sprintf(`logLevel: debug
kubeConfig: %s
templatePath: %s
outputPath: %s
command: %s
staticIPs: ["%s"]
minNodeCount: 2
resyncInterval: 300
`, saKubeconfig(t, adminCfg, cs, e.dir), e.path("template.tmpl"), e.path("output"), e.path("cmd.sh"), staticIP)
	write(t, e.path("config.yaml"), config, 0o644)
	write(t, e.path("template.tmpl"), ipsTmpl, 0o644)
	write(t, e.path("cmd.sh"), fmt.Sprintf("#!/bin/sh\necho \"$1\" >> %s\n", e.path("cmd.log")), 0o755)
	return e
}

func (e *env) path(name string) string { return filepath.Join(e.dir, name) }

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// saKubeconfig writes a kubeconfig for the least-privilege node-ip-watcher
// ServiceAccount from k8s-manifests/, the same shape the README describes.
func saKubeconfig(t *testing.T, adminCfg *rest.Config, cs kubernetes.Interface, dir string) string {
	t.Helper()
	exp := int64(3600)
	tok, err := cs.CoreV1().ServiceAccounts("default").CreateToken(context.Background(), "node-ip-watcher",
		&authv1.TokenRequest{Spec: authv1.TokenRequestSpec{ExpirationSeconds: &exp}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create SA token (are k8s-manifests applied?): %v", err)
	}
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["kind"] = &clientcmdapi.Cluster{Server: adminCfg.Host, CertificateAuthorityData: adminCfg.CAData}
	cfg.AuthInfos["node-ip-watcher"] = &clientcmdapi.AuthInfo{Token: tok.Status.Token}
	cfg.Contexts["node-ip-watcher"] = &clientcmdapi.Context{Cluster: "kind", AuthInfo: "node-ip-watcher"}
	cfg.CurrentContext = "node-ip-watcher"
	path := filepath.Join(dir, "sa-kubeconfig")
	if err := clientcmd.WriteToFile(*cfg, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// createNode creates a Node with no kubelet behind it, so its ExternalIP sticks.
func createNode(t *testing.T, cs kubernetes.Interface, name, ip string) {
	t.Helper()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{nodeLabel: "true"}}}
	if _, err := cs.CoreV1().Nodes().Create(context.Background(), n, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	setNodeIP(t, cs, name, ip)
}

func setNodeIP(t *testing.T, cs kubernetes.Interface, name, ip string) {
	t.Helper()
	ctx := context.Background()
	// The node lifecycle controller also writes status: retry on conflict.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		n, err := cs.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		n.Status.Addresses = nil
		if ip != "" {
			n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeExternalIP, Address: ip}}
		}
		_, err = cs.CoreV1().Nodes().UpdateStatus(ctx, n, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func labelNode(t *testing.T, cs kubernetes.Interface, name, k, v string) {
	t.Helper()
	ctx := context.Background()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		n, err := cs.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		n.Labels[k] = v
		_, err = cs.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func deleteNode(t *testing.T, cs kubernetes.Interface, name string) {
	t.Helper()
	if err := cs.CoreV1().Nodes().Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}

func cleanupNodes(t *testing.T, cs kubernetes.Interface) {
	t.Helper()
	ctx := context.Background()
	sel := metav1.ListOptions{LabelSelector: nodeLabel + "=true"}
	nodes, err := cs.CoreV1().Nodes().List(ctx, sel)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes.Items {
		if err := cs.CoreV1().Nodes().Delete(ctx, n.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	eventually(t, wait, func() bool {
		l, err := cs.CoreV1().Nodes().List(ctx, sel)
		return err == nil && len(l.Items) == 0
	}, "e2e nodes deleted")
}

// startBinary runs the watcher; the returned stop is idempotent and also runs at cleanup.
func (e *env) startBinary(t *testing.T) (stop func()) {
	t.Helper()
	logFile, err := os.OpenFile(e.path("watcher.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(e.binary, "--config", e.path("config.yaml"), "--metrics-addr", e.metricsAddr)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	// t.Cleanup doesn't run when go test panics on -timeout: let the kernel stop the child.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			<-done
		}
		logFile.Close()
	}
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			if b, err := os.ReadFile(e.path("watcher.log")); err == nil {
				t.Logf("watcher log:\n%s", b)
			}
		}
	})
	eventually(t, wait, func() bool { return e.httpStatus("/healthz") == http.StatusOK }, "/healthz up")
	return stop
}

func (e *env) httpStatus(path string) int {
	resp, err := http.Get("http://" + e.metricsAddr + path)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// metric returns the value of the exact series (e.g. `name{label="x"}`), or -1.
func (e *env) metric(t *testing.T, series string) float64 {
	t.Helper()
	resp, err := http.Get("http://" + e.metricsAddr + "/metrics")
	if err != nil {
		return -1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, line := range strings.Split(string(body), "\n") {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return f
		}
	}
	return -1
}

// waitLog waits until a watcher log line has appeared n times; the watcher logs
// it after deciding not to render.
func (e *env) waitLog(t *testing.T, substr string, n int) {
	t.Helper()
	eventually(t, wait, func() bool { return strings.Count(readFile(t, e.path("watcher.log")), substr) >= n },
		fmt.Sprintf("log %dx: %s", n, substr))
}

func (e *env) output(t *testing.T) string { return readFile(t, e.path("output")) }

func (e *env) cmdRuns(t *testing.T) int { return strings.Count(readFile(t, e.path("cmd.log")), "\n") }

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func eventually(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s: %s", timeout, msg)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func expectRuns(t *testing.T, e *env, want int) {
	t.Helper()
	if n := e.cmdRuns(t); n != want {
		t.Fatalf("expected %d command runs, got %d", want, n)
	}
}

func TestSmoke(t *testing.T) {
	e := setup(t)
	cs := e.cs

	// 1. Below minNodeCount: nothing rendered. kind's own node has no ExternalIP.
	createNode(t, cs, "e2e-a", "203.0.113.1")
	e.startBinary(t)
	e.waitLog(t, "Safety check failed", 1) // debounced render ran and was skipped
	if v := e.metric(t, "k8s_node_watcher_nodes_current"); v != 1 {
		t.Fatalf("nodes_current = %v, want 1", v)
	}
	if out := e.output(t); out != "" {
		t.Fatalf("below min: expected no output, got %q", out)
	}
	expectRuns(t, e, 0)

	// 2. Reaching minNodeCount renders.
	createNode(t, cs, "e2e-b", "203.0.113.2")
	want := "203.0.113.1\n203.0.113.2\n" + staticIP + "\n"
	eventually(t, wait, func() bool { return e.output(t) == want && e.cmdRuns(t) == 1 }, "both nodes rendered, command run")

	// 3. IP change re-renders.
	setNodeIP(t, cs, "e2e-b", "203.0.113.9")
	want = "203.0.113.1\n203.0.113.9\n" + staticIP + "\n"
	eventually(t, wait, func() bool { return e.output(t) == want && e.cmdRuns(t) == 2 }, "IP change rendered, command run")

	// 4. Unrelated updates (label, node controller marking fake nodes NotReady) don't re-run.
	updates := e.metric(t, `k8s_node_watcher_events_total{event_type="UPDATE"}`)
	labelNode(t, cs, "e2e-a", "foo", "bar")
	eventually(t, wait, func() bool {
		return e.metric(t, `k8s_node_watcher_events_total{event_type="UPDATE"}`) > updates
	}, "label UPDATE processed")
	eventually(t, 120*time.Second, func() bool {
		n, err := cs.CoreV1().Nodes().Get(context.Background(), "e2e-a", metav1.GetOptions{})
		if err != nil {
			return false
		}
		for _, taint := range n.Spec.Taints {
			// Set by the node lifecycle controller (not-ready is set at creation, so
			// it proves nothing); the watcher saw all its writes since step 1.
			if taint.Key == "node.kubernetes.io/unreachable" {
				return true
			}
		}
		return false
	}, "node controller tainted fake node")
	// Events for one object arrive in order: once this sentinel UPDATE is handled,
	// the taint and status UPDATEs before it are too.
	updates = e.metric(t, `k8s_node_watcher_events_total{event_type="UPDATE"}`)
	labelNode(t, cs, "e2e-a", "sentinel", "1")
	eventually(t, wait, func() bool {
		return e.metric(t, `k8s_node_watcher_events_total{event_type="UPDATE"}`) > updates
	}, "sentinel UPDATE processed")
	expectRuns(t, e, 2)

	// 5. Delete below minNodeCount is blocked.
	deleteNode(t, cs, "e2e-b")
	e.waitLog(t, "Safety check failed", 2)
	if out := e.output(t); out != want {
		t.Fatalf("below min: output changed to %q", out)
	}
	expectRuns(t, e, 2)

	// 6. Metrics reflect the run.
	if v := e.metric(t, `k8s_node_watcher_command_executions_total{result="success"}`); v != 2 {
		t.Fatalf("command success metric = %v, want 2", v)
	}
	if v := e.metric(t, "k8s_node_watcher_nodes_current"); v != 1 {
		t.Fatalf("nodes_current = %v, want 1", v)
	}
}

func TestRestartRendersOnce(t *testing.T) {
	e := setup(t)
	for i, name := range []string{"e2e-a", "e2e-b", "e2e-c"} {
		createNode(t, e.cs, name, fmt.Sprintf("203.0.113.%d", i+1))
	}

	stop := e.startBinary(t)
	eventually(t, wait, func() bool { return e.metric(t, "k8s_node_watcher_nodes_current") == 3 }, "synced with 3 nodes")
	eventually(t, wait, func() bool { return e.cmdRuns(t) >= 1 }, "startup render")
	expectRuns(t, e, 1)
	first := e.output(t)
	stop()

	e.startBinary(t)
	eventually(t, wait, func() bool { return e.cmdRuns(t) >= 2 }, "render after restart")
	expectRuns(t, e, 2)
	if out := e.output(t); out != first {
		t.Fatalf("output differs after restart:\n%q\n%q", first, out)
	}
	if v := e.metric(t, "k8s_node_watcher_nodes_current"); v != 3 {
		t.Fatalf("nodes_current = %v, want 3", v)
	}
}
