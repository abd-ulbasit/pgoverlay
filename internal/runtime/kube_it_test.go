// Kubernetes integration tests against the pgoverlay-test kind cluster
// (hack/kind-up.sh). Gated by PGOVERLAY_K8S_IT=1. External test package:
// the e2e test drives the engine, which imports runtime.
package runtime_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	"github.com/abd-ulbasit/pgoverlay/internal/cow"
	"github.com/abd-ulbasit/pgoverlay/internal/engine"
	"github.com/abd-ulbasit/pgoverlay/internal/registry"
	rt "github.com/abd-ulbasit/pgoverlay/internal/runtime"
)

const (
	kindCluster  = "pgoverlay-test"
	kubeNS       = "default"
	kindNodeName = "pgoverlay-test-control-plane" // single node = storage node
	kubeDataRoot = "/var/lib/pgoverlay"           // inside the kind node container (under its /var volume, so overlay upperdirs work)
)

// kubeIT ensures the kind cluster exists and returns the driver plus raw
// client-go handles (for the source pod and port-forwarding).
func kubeIT(t *testing.T) (*rt.KubeDriver, *kubernetes.Clientset, *rest.Config) {
	t.Helper()
	if os.Getenv("PGOVERLAY_K8S_IT") != "1" {
		t.Skip("set PGOVERLAY_K8S_IT=1 to run kubernetes integration tests")
	}
	if out, err := exec.Command("../../hack/kind-up.sh").CombinedOutput(); err != nil {
		t.Fatalf("hack/kind-up.sh: %v\n%s", err, out)
	}
	kc, err := exec.Command("kind", "get", "kubeconfig", "--name", kindCluster).Output()
	if err != nil {
		t.Fatalf("kind get kubeconfig: %v", err)
	}
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kcPath, kc, 0o600); err != nil {
		t.Fatal(err)
	}
	drv, err := rt.NewKubeDriver(kcPath, kubeNS, kindNodeName, kubeDataRoot)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kcPath)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return drv, cs, cfg
}

func TestKubeVolumeAndHelperRoundtrip(t *testing.T) {
	drv, _, _ := kubeIT(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	vol := "pgoverlay-test-vol"
	if err := drv.CreateVolume(ctx, vol, map[string]string{"pgoverlay.managed": "true"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := drv.RemoveVolume(ctx, vol); err != nil {
			t.Errorf("remove volume: %v", err)
		}
	})

	// write via one helper, verify (and check the labels file) via another
	if _, err := drv.RunHelper(ctx, rt.HelperSpec{
		Image:  "alpine:3.21",
		Cmd:    []string{"sh", "-c", "echo hello > /data/probe"},
		Mounts: []rt.Mount{{Volume: vol, Target: "/data"}},
	}); err != nil {
		t.Fatal(err)
	}
	// successful helpers return their captured output (pod logs)
	out, err := drv.RunHelper(ctx, rt.HelperSpec{
		Image:  "alpine:3.21",
		Cmd:    []string{"sh", "-c", "cat /data/probe && grep -q pgoverlay.managed /data/.pgoverlay-labels.json"},
		Mounts: []rt.Mount{{Volume: vol, Target: "/data", ReadOnly: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "hello") {
		t.Fatalf("helper output %q, want it to contain %q", out, "hello")
	}
	// failing helper surfaces its logs in the error
	_, err = drv.RunHelper(ctx, rt.HelperSpec{Image: "alpine:3.21", Cmd: []string{"sh", "-c", "echo boom >&2; exit 3"}})
	if err == nil {
		t.Fatal("want error from non-zero helper exit")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("helper error %q does not include pod logs", err)
	}
}

// TestKubeHelperEnvThroughSecret runs a helper whose environment carries a
// password on a real kubelet: the value must reach the process (through the
// helper's Secret), must never appear in the Pod object, and no helper Secret
// may be left behind.
func TestKubeHelperEnvThroughSecret(t *testing.T) {
	drv, cs, _ := kubeIT(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const pw = "it-helper-s3cret"

	// Snapshot every helper pod object the API server stores while it runs.
	seen := make(chan string, 64)
	w, err := cs.CoreV1().Pods(kubeNS).Watch(ctx, metav1.ListOptions{LabelSelector: "pgoverlay.role=helper"})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	go func() {
		for ev := range w.ResultChan() {
			if pod, ok := ev.Object.(*corev1.Pod); ok {
				seen <- fmt.Sprintf("%+v", pod.Spec)
			}
		}
		close(seen)
	}()

	// The command compares against the password split into two adjacent
	// shell words ("it-helpe""r-s3cret"), so the Pod's own command line never
	// contains the literal value the scan below looks for; only Env could.
	half := len(pw) / 2
	out, err := drv.RunHelper(ctx, rt.HelperSpec{
		Image: "alpine:3.21",
		Cmd: []string{"sh", "-c", `test "$PGPASSWORD" = "` + pw[:half] + `""` + pw[half:] + `" && echo env-ok
PGPASSWORD() { echo command-substitution; }
echo "$(PGPASSWORD)" '$$'`},
		Env: []string{"PGPASSWORD=" + pw},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "env-ok") {
		t.Fatalf("helper did not receive its environment: %q", out)
	}
	if !strings.Contains(out, "command-substitution $$") {
		t.Errorf("the kubelet changed the helper's command: %q", out)
	}
	w.Stop()
	for spec := range seen {
		if strings.Contains(spec, pw) {
			t.Fatalf("the helper Pod object carried the password: %s", spec)
		}
	}
	left, err := cs.CoreV1().Secrets(kubeNS).List(ctx, metav1.ListOptions{LabelSelector: "pgoverlay.role=helper"})
	if err != nil {
		t.Fatal(err)
	}
	if len(left.Items) != 0 {
		t.Fatalf("%d helper Secrets left behind", len(left.Items))
	}
}

// startSourcePod runs a vanilla "production" postgres pod the engine will
// seed from (the kube equivalent of pgctltest.StartSourcePG): wal_level=replica,
// replication pg_hba entry appended + reloaded after startup.
func startSourcePod(t *testing.T, ctx context.Context, drv *rt.KubeDriver, cs *kubernetes.Clientset) (podIP string) {
	t.Helper()
	const name = "pgoverlay-it-source"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: kubeNS},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:  "postgres",
				Image: "postgres:17",
				Env:   []corev1.EnvVar{{Name: "POSTGRES_PASSWORD", Value: "secret"}},
				Args:  []string{"-c", "wal_level=replica", "-c", "max_wal_senders=4"},
			}},
		},
	}
	if _, err := cs.CoreV1().Pods(kubeNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := drv.StopRemove(ctx, name); err != nil {
			t.Errorf("remove source pod: %v", err)
		}
	})
	// The official image starts a *temporary* postgres during initdb:
	// pg_isready can succeed against it, and an exec issued in the gap while
	// it restarts as the final server fails with "socket ... No such file or
	// directory". Gate on the image's init-complete log marker first.
	waitForPodLog(t, ctx, cs, name, 2*time.Minute, "PostgreSQL init process complete")
	waitExecOK(t, ctx, drv, name, 2*time.Minute, []string{"pg_isready", "-U", "postgres", "-h", "/var/run/postgresql"})
	// stock pg_hba has no remote replication entry; pg_basebackup from the
	// helper pod would be rejected without this
	if err := drv.Exec(ctx, name, []string{"sh", "-c", `echo 'host replication all all scram-sha-256' >> "$PGDATA/pg_hba.conf"`}); err != nil {
		t.Fatal(err)
	}
	if err := drv.Exec(ctx, name, []string{"psql", "-U", "postgres", "-c", "SELECT pg_reload_conf()"}); err != nil {
		t.Fatal(err)
	}
	info, err := drv.Inspect(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if info.Host == "" {
		t.Fatal("source pod has no IP")
	}
	return info.Host
}

// waitForPodLog polls the pod's log until it contains marker.
func waitForPodLog(t *testing.T, ctx context.Context, cs *kubernetes.Clientset, pod string, timeout time.Duration, marker string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		raw, err := cs.CoreV1().Pods(kubeNS).GetLogs(pod, &corev1.PodLogOptions{}).DoRaw(ctx)
		if err == nil {
			last = string(raw)
			if strings.Contains(last, marker) {
				return
			}
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("pod %s log never contained %q; last log tail: %s", pod, marker, tail(last, 500))
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func waitExecOK(t *testing.T, ctx context.Context, drv *rt.KubeDriver, pod string, timeout time.Duration, cmd []string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		if last = drv.Exec(ctx, pod, cmd); last == nil {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("pod %s never became ready: %v", pod, last)
}

// forwardPort port-forwards local:5432 to the pod via client-go SPDY and
// returns the local port (how the host-side test reaches pod IPs).
func forwardPort(t *testing.T, cfg *rest.Config, cs *kubernetes.Clientset, pod string) int {
	t.Helper()
	transport, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	url := cs.CoreV1().RESTClient().Post().
		Resource("pods").Namespace(kubeNS).Name(pod).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, "POST", url)
	stopCh, readyCh := make(chan struct{}), make(chan struct{})
	fw, err := portforward.New(dialer, []string{"0:5432"}, stopCh, readyCh, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := fw.ForwardPorts(); err != nil {
			t.Logf("port-forward %s: %v", pod, err)
		}
	}()
	t.Cleanup(func() { close(stopCh) })
	select {
	case <-readyCh:
	case <-time.After(30 * time.Second):
		t.Fatalf("port-forward to %s not ready", pod)
	}
	ports, err := fw.GetPorts()
	if err != nil || len(ports) != 1 {
		t.Fatalf("forwarded ports: %v %v", ports, err)
	}
	return int(ports[0].Local)
}

func queryInt(t *testing.T, ctx context.Context, port int, q string) int {
	t.Helper()
	c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:secret@127.0.0.1:%d/postgres", port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var n int
	if err := c.QueryRow(ctx, q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestKubeEndToEndBranching(t *testing.T) {
	drv, cs, cfg := kubeIT(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	srcIP := startSourcePod(t, ctx, drv, cs)
	if err := drv.Exec(ctx, "pgoverlay-it-source", []string{"psql", "-U", "postgres", "-c",
		`CREATE TABLE accounts(id int primary key, balance int);
		 INSERT INTO accounts SELECT i, 100 FROM generate_series(1,10000) i`}); err != nil {
		t.Fatal(err)
	}

	r, err := registry.Open(t.TempDir() + "/it.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() }) // after the destroy cleanups below (LIFO)
	e := engine.New(r, drv, "postgres:17")

	src := &registry.Source{Name: "k8s-main", PGVersion: "17", ConnHost: srcIP, ConnPort: 5432, ConnUser: "postgres"}
	start := time.Now()
	if err := e.AddSource(ctx, src, "secret"); err != nil {
		t.Fatal(err)
	}
	t.Logf("source seeded in %s", time.Since(start))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := e.RemoveSource(ctx, "k8s-main"); err != nil {
			t.Errorf("remove source: %v", err)
		}
	})

	start = time.Now()
	b, err := e.CreateBranch(ctx, "k8s-pr-1", "k8s-main", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("branch k8s-pr-1 created in %s (pod %s, host %s:%d)", time.Since(start), b.ContainerID, b.Host, b.Port)
	destroyed := false
	t.Cleanup(func() {
		if destroyed {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := e.DestroyBranch(ctx, "k8s-pr-1"); err != nil {
			t.Errorf("destroy k8s-pr-1: %v", err)
		}
	})
	if b.ContainerID != "pgoverlay-br-k8s-pr-1" {
		t.Errorf("branch pod name = %q", b.ContainerID)
	}
	if b.Host == "" || b.Host == "127.0.0.1" || b.Port != 5432 {
		t.Errorf("branch address = %s:%d, want pod IP:5432", b.Host, b.Port)
	}

	// SQL through the branch pod (port-forward stands in for in-cluster access)
	branchPort := forwardPort(t, cfg, cs, b.ContainerID)
	if n := queryInt(t, ctx, branchPort, `SELECT count(*) FROM accounts`); n != 10000 {
		t.Fatalf("branch rows = %d", n)
	}
	// writes to the branch must not reach the source
	{
		c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:secret@127.0.0.1:%d/postgres", branchPort))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, `UPDATE accounts SET balance = 0`); err != nil {
			t.Fatal(err)
		}
		c.Close(ctx)
	}
	srcPort := forwardPort(t, cfg, cs, "pgoverlay-it-source")
	if n := queryInt(t, ctx, srcPort, `SELECT sum(balance) FROM accounts`); n != 1000000 {
		t.Fatalf("source mutated! sum=%d", n)
	}

	if list, err := drv.ListManaged(ctx); err != nil || len(list) != 1 {
		t.Fatalf("ListManaged = %v, %v (want the one branch pod)", list, err)
	}

	start = time.Now()
	if err := e.DestroyBranch(ctx, "k8s-pr-1"); err != nil {
		t.Fatal(err)
	}
	destroyed = true
	t.Logf("branch destroyed in %s", time.Since(start))
	if _, err := cs.CoreV1().Pods(kubeNS).Get(ctx, b.ContainerID, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("branch pod still present after destroy (err=%v)", err)
	}
	if list, err := drv.ListManaged(ctx); err != nil || len(list) != 0 {
		t.Errorf("ListManaged after destroy = %v, %v", list, err)
	}
}

// TestKubeCowLazyRWReadsCopyNothing is #49 on the hostPath backend: a branch
// pod the engine creates runs the lazyrw shim (cow-mode lazyrw), and a
// read-only pass over a ~40 MB table (count, EXPLAIN, pg_relation_size) grows
// its rw layer by less than 2 MiB and leaves the table's file out of the
// upper layer. The control, a --lazyrw=off engine on the same source, copies
// the table on the same read. The source never vacuums the table: the seed
// settle (on by default) freezes it once in the seed, so reads in a branch
// set no hint bits. The data is small so the kube job stays quick.
func TestKubeCowLazyRWReadsCopyNothing(t *testing.T) {
	drv, cs, cfg := kubeIT(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	const srcPod, rows = "pgoverlay-it-source", 120000
	srcIP := startSourcePod(t, ctx, drv, cs)
	if err := drv.Exec(ctx, srcPod, []string{"psql", "-U", "postgres", "-v", "ON_ERROR_STOP=1", "-c",
		fmt.Sprintf(`CREATE TABLE big AS SELECT g AS id, repeat('x', 300) AS pad FROM generate_series(1, %d) g`, rows)}); err != nil {
		t.Fatal(err)
	}
	out, err := drv.ExecOutput(ctx, srcPod, []string{"psql", "-U", "postgres", "-tAc", `SELECT pg_relation_size('big')`})
	if err != nil {
		t.Fatal(err)
	}
	tableBytes, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		t.Fatalf("source table size %q: %v", out, err)
	}

	r, err := registry.Open(t.TempDir() + "/it.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() }) // after the destroy cleanups below (LIFO)

	e := engine.New(r, drv, "postgres:17")                              // lazyrw on: the default
	eOff := engine.New(r, drv, "postgres:17", engine.WithLazyRW(false)) // --lazyrw=off, same registry

	src := &registry.Source{Name: "k8s-cow", PGVersion: "17", ConnHost: srcIP, ConnPort: 5432, ConnUser: "postgres"}
	start := time.Now()
	if err := e.AddSource(ctx, src, "secret"); err != nil {
		t.Fatal(err)
	}
	t.Logf("source seeded and settled in %s (table big: %d rows, %d bytes)", time.Since(start).Round(time.Millisecond), rows, tableBytes)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := e.RemoveSource(ctx, src.Name); err != nil {
			t.Errorf("remove source: %v", err)
		}
	})

	create := func(eng *engine.Engine, name string) (*registry.Branch, int) {
		t.Helper()
		start := time.Now()
		b, err := eng.CreateBranch(ctx, name, src.Name, 0)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if err := eng.DestroyBranch(ctx, name); err != nil {
				t.Errorf("destroy %s: %v", name, err)
			}
		})
		t.Logf("branch %s created in %s (pod %s)", name, time.Since(start).Round(time.Millisecond), b.ContainerID)
		return b, forwardPort(t, cfg, cs, b.ContainerID)
	}
	// cowMode reads the mode the branch's entrypoint recorded and its detail
	// line (the preloaded build, or why the shim is not active)
	cowMode := func(b *registry.Branch) (mode, detail string) {
		t.Helper()
		out, err := drv.ExecOutput(ctx, b.ContainerID, []string{"cat", cow.CowModePath})
		if err != nil {
			t.Fatalf("read cow-mode of %s: %v", b.Name, err)
		}
		mode, detail, _ = strings.Cut(strings.TrimSpace(out), "\n")
		return mode, detail
	}
	// inUpper reports whether a data-dir-relative path has an entry in the
	// branch's upper layer (the hostPath directory, seen from the branch pod)
	inUpper := func(b *registry.Branch, rel string) bool {
		t.Helper()
		out, err := drv.ExecOutput(ctx, b.ContainerID, []string{"sh", "-c",
			`if [ -e "$1" ]; then echo yes; else echo no; fi`, "in-upper", cow.RWPath + "/upper/" + rel})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out) == "yes"
	}
	largestUpper := func(b *registry.Branch) string {
		out, err := drv.ExecOutput(ctx, b.ContainerID, []string{"sh", "-c",
			"cd " + cow.RWPath + "/upper && find . -type f -exec du -b {} + | sort -rn | head -n 12"})
		if err != nil {
			return err.Error()
		}
		return out
	}
	usage := func(eng *engine.Engine, b *registry.Branch) int64 {
		t.Helper()
		n, err := eng.BranchUsage(ctx, b.Name)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// readGrowth is how much a read-only pass over big grows the branch's rw
	// layer (BranchUsage: du -sb of its hostPath directory, from a helper
	// pod). Both sides are measured after a CHECKPOINT, so the WAL segment
	// the first checkpoint record copies up is counted before the read. It
	// also returns the Buffers line of the scan's plan, for the log.
	readGrowth := func(eng *engine.Engine, b *registry.Branch, port int) (growth int64, buffers string) {
		t.Helper()
		c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:secret@127.0.0.1:%d/postgres", port))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, `CHECKPOINT`); err != nil {
			t.Fatal(err)
		}
		before := usage(eng, b)
		var n int64
		if err := c.QueryRow(ctx, `SELECT count(*) FROM big`).Scan(&n); err != nil || n != rows {
			t.Fatalf("%s: count(*) = %d, %v; want %d", b.Name, n, err, rows)
		}
		plan, err := c.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS) SELECT * FROM big WHERE pad <> repeat('x', 300)`)
		if err != nil {
			t.Fatal(err)
		}
		for plan.Next() {
			var line string
			if err := plan.Scan(&line); err != nil {
				t.Fatal(err)
			}
			if l := strings.TrimSpace(line); buffers == "" && strings.HasPrefix(l, "Buffers:") {
				buffers = l
			}
		}
		if err := plan.Err(); err != nil {
			t.Fatal(err)
		}
		var size int64
		if err := c.QueryRow(ctx, `SELECT pg_relation_size('big')`).Scan(&size); err != nil || size != tableBytes {
			t.Fatalf("%s: pg_relation_size = %d, %v; want %d", b.Name, size, err, tableBytes)
		}
		if _, err := c.Exec(ctx, `CHECKPOINT`); err != nil {
			t.Fatal(err)
		}
		return usage(eng, b) - before, buffers
	}

	// lazyrw (the default): the shim is active and the read copies nothing
	b, port := create(e, "k8s-cow-lrw")
	mode, detail := cowMode(b)
	if mode != cow.CowModeLazyRW {
		t.Fatalf("%s cow-mode = %q (%s), want %q", b.Name, mode, detail, cow.CowModeLazyRW)
	}
	t.Logf("%s cow-mode %s, shim %s", b.Name, mode, detail)
	if n := e.CowModeCounts()[cow.CowModeLazyRW]; n != 1 {
		t.Errorf("CowModeCounts[lazyrw] = %d, want 1", n)
	}
	var rel string
	{
		c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:secret@127.0.0.1:%d/postgres", port))
		if err != nil {
			t.Fatal(err)
		}
		err = c.QueryRow(ctx, `SELECT pg_relation_filepath('big')`).Scan(&rel)
		c.Close(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}
	g, buffers := readGrowth(e, b, port)
	t.Logf("lazyrw: a read of the %d-byte table grew the branch by %d bytes (scan %s)", tableBytes, g, buffers)
	if g >= 2<<20 {
		t.Errorf("a read of the %d-byte table grew the lazyrw branch by %d bytes, want < 2 MiB; largest files in its upper layer:\n%s",
			tableBytes, g, largestUpper(b))
	}
	if inUpper(b, rel) {
		t.Errorf("the read copied big (%s) into the lazyrw branch's upper layer", rel)
	}

	// control: with lazyrw off, Postgres's read-write open of the table's
	// file copies it up in full on the same read
	off, offPort := create(eOff, "k8s-cow-off")
	if mode, detail := cowMode(off); mode != cow.CowModeOff {
		t.Fatalf("%s cow-mode = %q (%s), want %q", off.Name, mode, detail, cow.CowModeOff)
	}
	g, buffers = readGrowth(eOff, off, offPort)
	t.Logf("lazyrw off: the same read grew the branch by %d bytes (scan %s)", g, buffers)
	if g < tableBytes/2 {
		t.Errorf("with lazyrw off a read grew the branch by only %d bytes; the %d-byte table should have been copied", g, tableBytes)
	}
	if !inUpper(off, rel) {
		t.Errorf("with lazyrw off the read did not copy big (%s) into the branch's upper layer", rel)
	}
}
