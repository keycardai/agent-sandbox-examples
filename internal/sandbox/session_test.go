package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/keycardai/agent-sandbox-examples/internal/sandbox"
	"github.com/keycardai/agent-sandbox-examples/internal/zonesetup"
)

// publishedIssuer is an issuer the operator publishes.
const publishedIssuer = "https://published.example.org"

// stepIDs returns the IDs of a session's steps.
func stepIDs(session *sandbox.Session) []sandbox.StepID {
	ids := make([]sandbox.StepID, 0, len(session.Steps()))
	for _, step := range session.Steps() {
		ids = append(ids, step.ID)
	}
	return ids
}

// TestSessionSteps lists the steps for each way of publishing the issuer.
func TestSessionSteps(t *testing.T) {
	t.Parallel()
	deploy := []sandbox.StepID{
		sandbox.StepZone,
		sandbox.StepInstall,
		sandbox.StepSandbox,
		sandbox.StepPod,
		sandbox.StepChecks,
	}
	k3d := []sandbox.StepID{sandbox.StepCluster, sandbox.StepMirror, sandbox.StepIssuer, sandbox.StepImages}
	tests := []struct {
		name     string
		settings sandbox.Settings
		want     []sandbox.StepID
	}{
		{"a quick tunnel", sandbox.Settings{}, slices.Concat([]sandbox.StepID{sandbox.StepTunnel}, k3d, deploy)},
		{
			"a named tunnel",
			sandbox.Settings{sandbox.KeyTunnel: namedTunnel, sandbox.KeyIssuer: publishedIssuer},
			slices.Concat([]sandbox.StepID{sandbox.StepTunnel}, k3d, deploy),
		},
		{
			"issuer the operator publishes",
			sandbox.Settings{sandbox.KeyIssuer: publishedIssuer},
			slices.Concat(k3d, deploy),
		},
		{"existing cluster", existing(), slices.Concat([]sandbox.StepID{sandbox.StepIssuer}, deploy)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			local, _ := newLocal(t, tc.settings, "")
			if got := stepIDs(local.NewSession("127.0.0.1:8480", time.Second)); !slices.Equal(got, tc.want) {
				t.Errorf("steps = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSessionProblems finds what would stop a bring-up before any step
// runs: no settings, and a resource without a credential.
func TestSessionProblems(t *testing.T) {
	t.Parallel()
	local, _ := newLocal(t, sandbox.Settings{}, "")
	problems := local.NewSession("127.0.0.1:8480", time.Second).Problems()
	if len(problems) != 1 || !errors.Is(problems[0], sandbox.ErrSettings) {
		t.Errorf("problems with no settings = %v, want one ErrSettings", problems)
	}

	run := firstRun(t)
	session := run.local.NewSession("127.0.0.1:8480", time.Second)
	if problems = session.Problems(); len(problems) != 0 {
		t.Errorf("problems after init = %v, want none", problems)
	}
	if err := run.keychain.Delete(openRouterSecret); err != nil {
		t.Fatal(err)
	}
	problems = session.Problems()
	if len(problems) != 1 || !strings.Contains(problems[0].Error(), "resources[2]") {
		t.Errorf("problems = %v, want one about resources[2]", problems)
	}
}

// errMentionsFields is an error that names fields without being about one.
var errMentionsFields = errors.New("zone_url users resources[0] management_service_account")

// TestProblemSection sends a values file problem to the section that asks
// for its field, whatever else the error says. Text that only mentions a
// field names no section.
func TestProblemSection(t *testing.T) {
	t.Parallel()
	const valid = "management_api_url: https://api.keycard.ai\nzone_url: https://acme.keycard.cloud\n" +
		"management_service_account:\n  client_id: sa-1\nissuer_url: https://issuer.example.com\n"
	parse := func(doc string) error {
		t.Helper()
		_, err := zonesetup.ParseValues(strings.NewReader(doc))
		if err == nil {
			t.Fatalf("ParseValues(%q) passed, want an error", doc)
		}
		return fmt.Errorf("the check for users@zone_url.example: %w", err)
	}
	account := zonesetup.ManagementServiceAccountValues{ClientSecretEnv: zonesetup.DefaultManagementSecretEnv}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"api url", parse(strings.Replace(valid, "https://api", "http://api", 1)), sandbox.SectionAccount},
		{"user", parse(valid + "users:\n  - email: not an email\n"), sandbox.SectionZone},
		{"resource", parse(valid + "resources:\n  - name: GitHub\n"), sandbox.SectionScenario},
		{"sign-in", fmt.Errorf("%w: invalid_client", zonesetup.ErrAuth), sandbox.SectionAccount},
		{"management secret", noSecret(t, zonesetup.Values{ManagementServiceAccount: account}, ""), sandbox.SectionAccount},
		{"resource secret", noSecret(t, zonesetup.Values{
			ManagementServiceAccount: account,
			Resources:                []zonesetup.ResourceValues{{SecretEnv: "TOKEN"}},
		}, account.ClientSecretEnv), sandbox.SectionScenario},
		{"mentions fields", errMentionsFields, ""},
	} {
		if got := sandbox.ProblemSection(tc.err); got != tc.want {
			t.Errorf("%s: ProblemSection(%v) = %q, want %q", tc.name, tc.err, got, tc.want)
		}
	}
}

// noSecret returns the error LoadSecrets gives for values when only the
// environment variable set is set.
func noSecret(t *testing.T, values zonesetup.Values, set string) error {
	t.Helper()
	_, err := zonesetup.LoadSecrets(&values,
		func(name string) (string, bool) { return "secret", name == set },
		func(string) ([]byte, error) { return nil, fs.ErrNotExist })
	if err == nil {
		t.Fatalf("LoadSecrets(%+v) passed, want an error", values)
	}
	return fmt.Errorf("loading the secrets: %w", err)
}

// TestSessionIssuerServiceStopped stops waiting for the issuer once the
// mirror the steps start is not running, instead of retrying until
// IssuerWait runs out.
func TestSessionIssuerServiceStopped(t *testing.T) {
	t.Parallel()
	local, _ := newLocal(t, sandbox.Settings{sandbox.KeyCluster: cluster, sandbox.KeyIssuer: "https://127.0.0.1:1"}, "")
	start := time.Now()
	err := local.NewSession("127.0.0.1:8480", time.Minute).Run(t.Context(), sandbox.StepIssuer, &bytes.Buffer{})
	checkErr(t, err, []error{sandbox.ErrService}, "the mirror is not running")
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Errorf("the issuer step took %s, want it to stop once it sees the mirror stopped", elapsed)
	}
}

// TestSessionPods reads the pods and their containers from kubectl.
func TestSessionPods(t *testing.T) {
	t.Parallel()
	pods := `{"items":[{"metadata":{"name":"` + userID + `","creationTimestamp":"2026-10-09T10:00:00Z"},
"status":{"phase":"Running",
"initContainerStatuses":[{"name":"egress-netsetup","ready":false,"restartCount":0,
  "state":{"terminated":{"reason":"Completed","exitCode":0}}}],
"containerStatuses":[{"name":"agent","ready":false,"restartCount":3,
  "state":{"waiting":{"reason":"CrashLoopBackOff"}}},
  {"name":"egress-proxy","ready":true,"restartCount":0,"state":{"running":{}}}]}}]}`
	local, _ := newLocal(t, sandbox.Settings{sandbox.KeyCluster: cluster, sandbox.KeyUserEmail: email},
		`case "$*" in *"get pods -o json") echo '`+strings.ReplaceAll(pods, "\n", "")+`' ;; esac`)
	writeFile(t, filepath.Join(local.Root, "local", "out", "zone-setup.yaml"), zoneSetupOutput)
	got, err := local.NewSession("127.0.0.1:8480", time.Second).Pods(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != userID {
		t.Fatalf("pods = %+v, want the user's pod", got)
	}
	want := []sandbox.ContainerStatus{
		{Name: "egress-netsetup", Init: true, State: "terminated", Reason: "Completed"},
		{Name: "agent", Restarts: 3, State: "waiting", Reason: "CrashLoopBackOff"},
		{Name: "egress-proxy", Ready: true, State: "running"},
	}
	if !slices.Equal(got[0].Containers, want) {
		t.Errorf("containers = %+v, want %+v", got[0].Containers, want)
	}
}

// TestMain runs the test binary as a service when the tunnel or mirror step
// starts it, as `<binary> <service> --listen <address>`, and runs the tests
// otherwise.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[2] == "--listen" {
		os.Exit(fakeService(os.Args[1], os.Args[3]))
	}
	os.Exit(m.Run())
}

// fakeService stands in for `sandbox tunnel` and `sandbox mirror`. It
// prints the settings that tell which tunnel runs, and the mirror answers
// HTTP on address. It runs until it is stopped, for a minute at most.
func fakeService(name, address string) int {
	_, _ = fmt.Fprintf(os.Stdout, "%s=%s %s=%s\n", sandbox.EnvConfig, os.Getenv(sandbox.EnvConfig),
		sandbox.KeyTunnel, os.Getenv(sandbox.KeyTunnel))
	if name == sandbox.ServiceMirror {
		listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", address)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 1
		}
		server := &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}
		go func() { _ = server.Serve(listener) }()
	}
	time.Sleep(time.Minute)
	return 0
}

// startStandIn starts sh, which sleeps, as the leader of a process group
// of its own, as the services are. With pidFile, it holds the lock on that
// file and its pid is in it, as for a service spawnService starts.
func startStandIn(t *testing.T, pidFile string) int {
	t.Helper()
	// The second command keeps sh from replacing itself with sleep.
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 30; :")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var lock *os.File
	if pidFile != "" {
		if err := os.MkdirAll(filepath.Dir(pidFile), 0o750); err != nil {
			t.Fatal(err)
		}
		var err error
		//nolint:gosec // G304: the path is the test's own pid file.
		if lock, err = os.OpenFile(pidFile, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		cmd.ExtraFiles = []*os.File{lock}
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	if lock != nil {
		if _, err := fmt.Fprintf(lock, "%d\n", cmd.Process.Pid); err != nil {
			t.Fatal(err)
		}
	}
	return cmd.Process.Pid
}

// TestServiceStatus counts a service that holds the lock on its pid file,
// and StopService stops it.
func TestServiceStatus(t *testing.T) {
	t.Parallel()
	local, _ := newLocal(t, sandbox.Settings{}, "")
	pidFile := filepath.Join(local.Root, "local", "out", sandbox.ServiceTunnel+".pid")
	if state := local.ServiceStatus(sandbox.ServiceTunnel); state.Running {
		t.Errorf("status with no pid file = %+v, want not running", state)
	}
	service := startStandIn(t, pidFile)
	if state := local.ServiceStatus(sandbox.ServiceTunnel); !state.Running || state.PID != service {
		t.Fatalf("status = %+v, want pid %d running", state, service)
	}
	if state := local.ServiceStatus(sandbox.ServiceMirror); state.Running {
		t.Errorf("mirror status = %+v, want not running", state)
	}
	if err := local.StopService(t.Context(), sandbox.ServiceTunnel); err != nil {
		t.Fatal(err)
	}
	if state := local.ServiceStatus(sandbox.ServiceTunnel); state.Running {
		t.Errorf("status after stop = %+v, want not running", state)
	}
}

// TestStopServiceURLFile deletes the quick tunnel's URL file the stopped
// tunnel left, and keeps one that another tunnel holds.
func TestStopServiceURLFile(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		local, _ := newLocal(t, sandbox.Settings{}, "")
		startStandIn(t, filepath.Join(local.Root, "local", "out", sandbox.ServiceTunnel+".pid"))
		const url = "https://quick-brown-fox.trycloudflare.com\n"
		if held {
			holdIssuerFile(t, local.QuickIssuerFile(), url)
		} else {
			writeFile(t, local.QuickIssuerFile(), url)
		}
		if err := local.StopService(t.Context(), sandbox.ServiceTunnel); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(local.QuickIssuerFile()); held != (err == nil) {
			t.Errorf("held = %t: the URL file after the stop: %v; want it kept only while held", held, err)
		}
	}
}

// TestServiceStatusUnlocked does not count a pid file that no service
// locks, whatever program runs with that pid, and StopService leaves that
// program alone.
func TestServiceStatusUnlocked(t *testing.T) {
	t.Parallel()
	local, _ := newLocal(t, sandbox.Settings{}, "")
	pid := startStandIn(t, "")
	writeFile(t, filepath.Join(local.Root, "local", "out", sandbox.ServiceTunnel+".pid"), strconv.Itoa(pid)+"\n")
	if state := local.ServiceStatus(sandbox.ServiceTunnel); state.Running {
		t.Errorf("status = %+v, want not running", state)
	}
	if err := local.StopService(t.Context(), sandbox.ServiceTunnel); !errors.Is(err, sandbox.ErrNotRunning) {
		t.Errorf("StopService = %v, want ErrNotRunning", err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("the process is gone after StopService: %v", err)
	}
}

// TestSessionTunnel starts the tunnel the settings name, with the settings
// in its environment and no config file. It keeps that tunnel while it
// runs, and starts another for a tunnel of another name.
func TestSessionTunnel(t *testing.T) {
	t.Parallel()
	local, _ := newLocal(t, sandbox.Settings{}, "")
	t.Cleanup(func() { _ = local.StopService(context.Background(), sandbox.ServiceTunnel) })
	run := func(tunnel string) (string, sandbox.ServiceState) {
		t.Helper()
		named := *local
		named.Settings = sandbox.Settings{sandbox.KeyTunnel: tunnel, sandbox.KeyIssuer: publishedIssuer}
		out := &bytes.Buffer{}
		if err := named.NewSession("127.0.0.1:8480", time.Second).Run(t.Context(), sandbox.StepTunnel, out); err != nil {
			t.Fatal(err)
		}
		return out.String(), local.ServiceStatus(sandbox.ServiceTunnel)
	}

	_, first := run(namedTunnel)
	firstLog := statFile(t, first.LogPath)
	out, kept := run(namedTunnel)
	if !strings.Contains(out, "The tunnel "+namedTunnel+" is running.") || kept.PID != first.PID {
		t.Errorf("second run: pid %d, then %d; output %q; want the running tunnel kept", first.PID, kept.PID, out)
	}
	out, other := run("other-tunnel")
	if !strings.Contains(out, "Started the tunnel.") || !other.Running || other.PID == first.PID {
		t.Errorf("run with another tunnel: %+v, output %q; want a new tunnel", other, out)
	}
	want := sandbox.EnvConfig + "=" + sandbox.NoConfig + " " + sandbox.KeyTunnel + "=other-tunnel\n"
	if got := waitForFile(t, other.LogPath); got != want {
		t.Errorf("the tunnel's log = %q, want %q", got, want)
	}
	if os.SameFile(firstLog, statFile(t, other.LogPath)) {
		t.Errorf("the new tunnel's log is the first tunnel's file, want a new file")
	}
}

// statFile returns the file info of path.
func statFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// waitForFile returns the content of path once it has some, and fails the
// test after 30 seconds.
func waitForFile(t *testing.T, path string) string {
	t.Helper()
	// The whole package's tests start fake tools at once, which can slow
	// one down a lot, so the wait is long.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		//nolint:gosec // G304: the path is the test's own file.
		if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
			return string(raw)
		}
	}
	t.Fatalf("%s had nothing in it within 30 seconds", path)
	return ""
}

// TestSessionQuickTunnelHeld refuses to start a quick tunnel while another
// one, such as sandbox up in another terminal, holds the issuer file, and
// leaves that file in place.
func TestSessionQuickTunnelHeld(t *testing.T) {
	t.Parallel()
	local, _ := newLocal(t, sandbox.Settings{}, "")
	t.Cleanup(func() { _ = local.StopService(context.Background(), sandbox.ServiceTunnel) })
	holdIssuerFile(t, local.QuickIssuerFile(), "https://quick-brown-fox.trycloudflare.com\n")
	err := local.NewSession("127.0.0.1:8480", time.Second).Run(t.Context(), sandbox.StepTunnel, &bytes.Buffer{})
	checkErr(t, err, []error{sandbox.ErrTunnel}, "another quick tunnel is running")
	if _, err = os.Stat(local.QuickIssuerFile()); err != nil {
		t.Errorf("the issuer file: %v; want it kept", err)
	}
}

// TestSessionMirror starts the mirror on the session's address. It refuses
// while something else answers there, such as a mirror started in another
// terminal, because the step would pass with that one.
func TestSessionMirror(t *testing.T) {
	t.Parallel()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	local, _ := newLocal(t, sandbox.Settings{}, "")
	t.Cleanup(func() { _ = local.StopService(context.Background(), sandbox.ServiceMirror) })
	err = local.NewSession(address, time.Second).Run(t.Context(), sandbox.StepMirror, &bytes.Buffer{})
	checkErr(t, err, []error{sandbox.ErrService}, "something else answers on "+address)
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}

	// Another test can take a free port before the mirror listens on it, so
	// the mirror gets up to three.
	for range 3 {
		err = local.NewSession(freeAddr(t), time.Second).Run(t.Context(), sandbox.StepMirror, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "something else answers") {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if state := local.ServiceStatus(sandbox.ServiceMirror); !state.Running {
		t.Errorf("mirror status = %+v, want running", state)
	}
}

// fakeAPIStops is how zone-setup fails against the fake management API,
// which cannot create a provider. A step that gets this far ran zone-setup.
const fakeAPIStops = "create provider: returned HTTP status 405"

// TestSessionZoneIssuer runs the zone step with the issuer that is
// published now. Once the quick tunnel stops, the step refuses for want of
// an issuer.
func TestSessionZoneIssuer(t *testing.T) {
	t.Parallel()
	local := firstRun(t).local
	session := local.NewSession("127.0.0.1:8480", time.Second)
	holdIssuerFile(t, local.QuickIssuerFile(), "https://quick-brown-fox.trycloudflare.com\n")
	// zone-setup takes the issuer, then stops at the fake API.
	err := session.Run(t.Context(), sandbox.StepZone, &bytes.Buffer{})
	checkErr(t, err, []error{sandbox.ErrZoneSetup}, fakeAPIStops)
	if err = os.Remove(local.QuickIssuerFile()); err != nil {
		t.Fatal(err)
	}
	err = session.Run(t.Context(), sandbox.StepZone, &bytes.Buffer{})
	checkErr(t, err, []error{sandbox.ErrIssuer}, "no issuer")
}

// TestSessionStatusCluster lists the k3d clusters on each Status until the
// cluster exists, and again after the Session changes something. A list
// that fails is the status's ClusterErr.
func TestSessionStatusCluster(t *testing.T) {
	t.Parallel()
	settings := sandbox.Settings{sandbox.KeyCluster: "asp"}
	local, calls := newLocal(t, settings, `[[ "$*" == "cluster list -o json" ]] && cat "${CALLS%/*}/list"`+"\n")
	local.Getenv = func(key string) string { return settings[key] }
	local.Store = sandbox.NewStore(sandbox.NoConfig, &sandbox.Config{}, nil)
	session := local.NewSession("127.0.0.1:8480", time.Second)
	status := func(list string, want bool, wantLists int) sandbox.Status {
		t.Helper()
		if err := os.WriteFile(filepath.Join(filepath.Dir(calls), "list"), []byte(list), 0o600); err != nil {
			t.Fatal(err)
		}
		got := session.Status(t.Context())
		if lists := strings.Count(readCalls(t, calls), "cluster list"); got.ClusterExists != want || lists != wantLists {
			t.Errorf("with %s: ClusterExists %t after %d lists, want %t after %d",
				list, got.ClusterExists, lists, want, wantLists)
		}
		return got
	}

	status(`[]`, false, 1)
	status(`[]`, false, 2)
	status(`[{"name":"asp"}]`, true, 3)
	status(`[]`, true, 3)
	session.Reload()
	status(`[{"name":"asp"}]`, true, 4)
	session.Reload()
	got := status(`not a list`, false, 5)
	checkErr(t, got.ClusterErr, []error{sandbox.ErrDocker}, "something other than a cluster list")
}

// TestSessionStatusClusterName tells no cluster name, which means no
// cluster, from a name k3d refuses, which is a problem to show.
func TestSessionStatusClusterName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		wantErr []error
	}{
		{"", nil},
		{"Not_A_Cluster", []error{sandbox.ErrCluster}},
	} {
		local, _ := newLocal(t, sandbox.Settings{sandbox.KeyCluster: tc.name}, "")
		local.Store = sandbox.NewStore(sandbox.NoConfig, &sandbox.Config{}, nil)
		got := local.NewSession("127.0.0.1:8480", time.Second).Status(t.Context())
		if got.ClusterExists {
			t.Errorf("cluster %q: ClusterExists, want no cluster", tc.name)
		}
		if tc.wantErr == nil && got.ClusterErr != nil {
			t.Errorf("cluster %q: ClusterErr = %v, want none", tc.name, got.ClusterErr)
		}
		if tc.wantErr != nil {
			checkErr(t, got.ClusterErr, tc.wantErr, "lowercase letters")
		}
	}
}

// TestZoneEventsURLSecret fails before signing in when there is no client
// secret, or the keychain refuses to read it.
func TestZoneEventsURLSecret(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, refuse string
		want         []error
	}{
		{name: "no secret", want: []error{zonesetup.ErrMissingSecret}},
		{name: "keychain refuses", refuse: managementName, want: []error{sandbox.ErrKeychain, errRefused}},
	} {
		local, _ := newLocal(t, nil, "")
		keychain := newTestKeychain()
		keychain.getRefuse = tc.refuse
		local.Store = sandbox.NewStore(sandbox.NoConfig, &sandbox.Config{
			Account: sandbox.ConfigAccount{APIURL: "https://api.keycard.test", ClientID: "sa-events", Secret: managementName},
			Zone:    sandbox.ConfigZone{ID: zoneID, URL: zoneURL},
		}, keychain)
		local.Getenv = func(string) string { return "" }
		local.UseConfig()
		_, err := local.NewSession("127.0.0.1:8480", time.Second).ZoneEventsURL(t.Context())
		checkErr(t, err, tc.want, "signing in to find the zone's organization")
	}
}

// TestSessionReload reloads the settings while other goroutines read what
// runs, as the TUI does. The race detector fails it when a reload changes
// settings that a reader reads.
func TestSessionReload(t *testing.T) {
	t.Parallel()
	local, _ := newLocal(t, sandbox.Settings{}, "")
	local.Store = sandbox.NewStore(sandbox.NoConfig, &sandbox.Config{}, nil)
	session := local.NewSession("127.0.0.1:8480", time.Second)
	var readers sync.WaitGroup
	for range 2 {
		readers.Go(func() {
			for range 20 {
				_ = session.Status(t.Context())
				_ = session.Agents()
			}
		})
	}
	for range 20 {
		session.Reload()
	}
	readers.Wait()
}

// TestProblemsReadTheDemosCredentials checks that the zone-setup values take
// a resource's username from the demo. The keychain holds a token with a
// keycard+ placement prefix, which zone-setup refuses. With the demo's
// username, the same text is a password, which it accepts.
func TestProblemsReadTheDemosCredentials(t *testing.T) {
	const apiKeyName = "api-key"
	t.Parallel()
	const resource = "{identifier: https://api.example.com, name: Example, credential: api-key}"
	for _, tc := range []struct {
		name, resource, want string
	}{
		{name: "a token", resource: resource, want: "resources[0]: the token starts with a keycard+ placement prefix"},
		{name: "a password", resource: strings.Replace(resource, "}", ", username: client-1}", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			local, _ := newLocal(t, nil, "")
			addScenario(t, local.Root, agentName, strings.Replace(agentScenario, resource, tc.resource, 1), false)
			keychain := newTestKeychain()
			keychain.secrets[managementName] = goodSecret
			keychain.secrets[apiKeyName] = "keycard+header:X-Key:k3y"
			local.Store = sandbox.NewStore(sandbox.NoConfig, &sandbox.Config{
				Account: sandbox.ConfigAccount{APIURL: localAPI, ClientID: clientID, Secret: managementName},
				Zone:    sandbox.ConfigZone{ID: zoneID, URL: zoneURL},
				Agents:  sandbox.ConfigAgents{Default: email},
				Demo: sandbox.ConfigDemo{
					Name: agentName, Answers: map[string]string{"repo": agentRepo},
					Credentials: []sandbox.ConfigCredential{
						{Identifier: "https://api.example.com", Name: "Example", Secret: apiKeyName},
					},
				},
				Cluster: sandbox.ConfigCluster{Name: cluster, Issuer: testIssuer},
			}, keychain)
			local.UseConfig()
			problems := local.NewSession("127.0.0.1:8480", time.Second).Problems()
			switch {
			case tc.want == "" && len(problems) != 0:
				t.Errorf("problems = %v, want none", problems)
			case tc.want != "" && (len(problems) != 1 || !strings.Contains(problems[0].Error(), tc.want)):
				t.Errorf("problems = %v, want one that says %q", problems, tc.want)
			}
		})
	}
}

// localAPI and clientID are a management API and service account the tests
// never reach.
const localAPI, clientID = "https://127.0.0.1", "sa-1"
