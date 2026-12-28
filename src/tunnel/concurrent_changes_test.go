package tunnel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"reagent/common"
	"reagent/filesystem"
	"reagent/messenger"
	"reagent/messenger/topics"
	"reagent/testutil/fakes"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func appTunnel(app string, port uint64, protocol Protocol) TunnelConfig {
	return TunnelConfig{
		Subdomain: CreateSubdomain(protocol, 77, app, port, common.PROD),
		AppName:   app,
		Protocol:  protocol,
		LocalPort: 41000 + port,
	}
}

func tunnelNames(t *testing.T, m *FrpTunnelManager) []string {
	t.Helper()
	configs, err := m.GetTunnelConfig()
	require.NoError(t, err)
	names := make([]string, 0, len(configs))
	for _, cfg := range configs {
		names = append(names, cfg.Name)
	}
	return names
}

func fileProxyNames(t *testing.T, m *FrpTunnelManager) []string {
	t.Helper()
	data, err := os.ReadFile(m.configBuilder.ConfigPath)
	require.NoError(t, err)
	var written FrpcYamlConfig
	require.NoError(t, yaml.Unmarshal(data, &written))
	names := make([]string, 0, len(written.Proxies))
	for _, proxy := range written.Proxies {
		names = append(names, proxy.Name)
	}
	return names
}

// Every app syncs its ports in its own goroutine, and all of them change the one
// frpc config. No change gets lost, the file is the latest state, and the config
// stays usable.
func TestConfigChangesOfSeveralApps(t *testing.T) {
	m := newCapabilityTestManager(t)
	// Without a CA bundle to write before each change they overlap more.
	m.configBuilder.yamlConfig.Transport.TLS.TrustedCaFile = ""
	const apps, rounds = 8, 40

	var wg sync.WaitGroup
	for i := range apps {
		app := fmt.Sprintf("app%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("a config change panicked: %v", r)
				}
			}()
			for range rounds {
				m.configBuilder.AddTunnelConfig(appTunnel(app, 8080, TCP))
				_, _ = m.configBuilder.GetTunnelConfig()
				m.configBuilder.RemoveTunnelConfig(appTunnel(app, 8080, TCP))
				m.configBuilder.AddTunnelConfig(appTunnel(app, 9000, HTTP))
			}
		}()
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("a config change never returned")
	}

	want := make([]string, 0, apps)
	for i := range apps {
		want = append(want, fmt.Sprintf("77-app%d-9000-http", i))
	}
	assert.ElementsMatch(t, want, tunnelNames(t, m))
	assert.ElementsMatch(t, want, fileProxyNames(t, m))
}

// A change that panics gives the lock back: everything else that needs the
// config goes on.
func TestConfigChangePanicReleasesLock(t *testing.T) {
	m := newCapabilityTestManager(t)
	assert.Panics(t, func() { m.configBuilder.updateConfig(func() bool { panic("made up") }) })

	done := make(chan struct{})
	go func() { m.configBuilder.SaveConfig(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the config is locked for good")
	}
}

// slowExpose answers expose_port only when the test lets it.
type slowExpose struct {
	*fakes.Messenger
	entered chan struct{}
	answer  chan uint64
}

func (m *slowExpose) Call(ctx context.Context, topic topics.Topic, args []interface{}, kwargs common.Dict, options common.Dict, progress func(messenger.Result)) (messenger.Result, error) {
	if topic != topics.ExposePort {
		return m.Messenger.Call(ctx, topic, args, kwargs, options, progress)
	}
	m.entered <- struct{}{}
	return messenger.Result{Arguments: []interface{}{map[string]interface{}{"remote_port": <-m.answer}}}, nil
}

// stubFrpc puts a script in the place of frpc. It appends a line to the returned
// calls file per call, and fails while the returned fail file exists.
func stubFrpc(t *testing.T, m *FrpTunnelManager) (reloads func() int, failFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake frpc is a shell script")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	failFile = filepath.Join(dir, "fail")
	script := fmt.Sprintf("#!/bin/sh\necho x >> '%s'\n[ -e '%s' ] && { echo 'took too long'; exit 1; }\nexit 0\n", calls, failFile)
	require.NoError(t, os.WriteFile(filesystem.GetTunnelBinaryPath(m.config, "frpc"), []byte(script), 0o755))
	return func() int {
		data, _ := os.ReadFile(calls)
		return strings.Count(string(data), "x")
	}, failFile
}

type addResult struct {
	cfg TunnelConfig
	err error
}

func addInBackground(m *FrpTunnelManager, cfg TunnelConfig) chan addResult {
	result := make(chan addResult, 1)
	go func() {
		added, err := m.AddTunnel(cfg)
		result <- addResult{added, err}
	}()
	return result
}

// A tunnel removed while AddTunnel waits for its remote port does not come up
// when the port arrives.
func TestAddTunnelRemovedMeanwhile(t *testing.T) {
	m := newCapabilityTestManager(t)
	reloads, _ := stubFrpc(t, m)
	msg := &slowExpose{Messenger: fakes.NewMessenger(), entered: make(chan struct{}, 2), answer: make(chan uint64)}
	m.SetMessenger(msg)
	raw := appTunnel("sw", 8080, TCP)

	first := addInBackground(m, raw)
	<-msg.entered

	// Whoever looks for tunnels to remove finds it already.
	configs, err := m.GetTunnelConfig()
	require.NoError(t, err)
	require.Len(t, configs, 1)
	assert.Equal(t, "77-sw-8080-tcp", configs[0].Name)
	assert.Equal(t, "sw", configs[0].AppName)
	assert.Equal(t, uint64(8080), configs[0].DeclaredPort)
	assert.Equal(t, common.PROD, configs[0].Stage)
	assert.Empty(t, fileProxyNames(t, m))

	require.NoError(t, m.RemoveTunnel(configs[0]))
	removed := reloads()

	msg.answer <- 30009
	got := <-first
	require.ErrorIs(t, got.err, ErrTunnelRemoved)
	assert.Zero(t, got.cfg)
	assert.Empty(t, tunnelNames(t, m))
	assert.Empty(t, fileProxyNames(t, m))
	assert.Equal(t, removed, reloads(), "nothing changed, nothing to reload")

	// Removed and asked for again while the first add still waits: the later
	// add makes the tunnel, the earlier one does not touch it.
	first = addInBackground(m, raw)
	<-msg.entered
	require.NoError(t, m.RemoveTunnel(raw))
	second := addInBackground(m, raw)
	<-msg.entered

	msg.answer <- 30010
	msg.answer <- 30010
	errs := []error{(<-first).err, (<-second).err}
	require.ErrorIs(t, errs[0], ErrTunnelRemoved)
	require.NoError(t, errs[1])
	assert.Equal(t, []string{"77-sw-8080-tcp"}, fileProxyNames(t, m))
	require.NotNil(t, m.Get("77-sw-8080-tcp"))
	assert.Equal(t, uint64(30010), m.Get("77-sw-8080-tcp").Config.RemotePort)
}

// A removal whose reload fails leaves frpc serving a tunnel that is in no config
// any longer. The reload is repeated until it succeeds, with growing pauses, and
// not after that.
func TestFailedReloadIsRepeated(t *testing.T) {
	m := newCapabilityTestManager(t)
	reloads, failFile := stubFrpc(t, m)
	m.owedReload.backoff = 200 * time.Millisecond
	m.clientAlive.Store(true)

	web := appTunnel("sw", 8080, HTTP)
	_, err := m.AddTunnel(web)
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, 1, reloads(), "a reload that worked is not repeated")

	require.NoError(t, os.WriteFile(failFile, nil, 0o600))
	require.Error(t, m.RemoveTunnel(web))
	assert.Empty(t, fileProxyNames(t, m))
	require.Eventually(t, func() bool { return reloads() >= 4 }, 10*time.Second, 10*time.Millisecond, "repeated while it fails")

	m.owedReload.mu.Lock()
	failures := m.owedReload.failures
	m.owedReload.mu.Unlock()
	assert.GreaterOrEqual(t, failures, 2, "each try waits longer than the one before")

	require.NoError(t, os.Remove(failFile))
	require.Eventually(t, func() bool {
		m.owedReload.mu.Lock()
		defer m.owedReload.mu.Unlock()
		return m.owedReload.timer == nil && m.owedReload.failures == 0
	}, 10*time.Second, 10*time.Millisecond, "a reload that works settles it")

	settled := reloads()
	time.Sleep(500 * time.Millisecond)
	assert.Equal(t, settled, reloads())
}

// Without a client there is no tunnel to take down, and the next client reads
// the whole config: the pending reload is dropped instead of starting one.
func TestOwedReloadNeedsClient(t *testing.T) {
	m := newCapabilityTestManager(t)
	reloads, _ := stubFrpc(t, m)
	m.owedReload.backoff = 20 * time.Millisecond

	m.oweReload()
	require.Eventually(t, func() bool {
		m.owedReload.mu.Lock()
		defer m.owedReload.mu.Unlock()
		return m.owedReload.timer == nil && m.owedReload.failures == 0
	}, 5*time.Second, 5*time.Millisecond)
	assert.Zero(t, reloads())
	assert.False(t, m.supervising.Load())
}

// A reload settles what was owed when it began, not what was added since.
func TestReloadSettlesOnlyEarlierDebt(t *testing.T) {
	m := newCapabilityTestManager(t)
	t.Cleanup(func() { m.settleReload(m.reloadMarks()) })

	m.oweReload()
	marks := m.reloadMarks()
	m.oweReload()
	m.settleReload(marks)
	assert.NotNil(t, m.owedReload.timer)

	m.settleReload(m.reloadMarks())
	assert.Nil(t, m.owedReload.timer)
}

// onHostRoots is called before the host's CA store is read. Set through this and
// not by reassigning tunnelHostRoots, for the reason routeTestRoot gives.
var onHostRoots atomic.Pointer[func()]

func init() {
	hostRoots := tunnelHostRoots
	tunnelHostRoots = func() ([][]byte, error) {
		if hook := onHostRoots.Load(); hook != nil {
			(*hook)()
		}
		return hostRoots()
	}
}

// A tunnel is removed and at once asked for again. The removal, still at work,
// leaves the new entry alone.
func TestRemovalKeepsLaterAdd(t *testing.T) {
	m := newCapabilityTestManager(t)
	stubFrpc(t, m)
	web := appTunnel("sw", 8080, HTTP)
	_, err := m.AddTunnel(web)
	require.NoError(t, err)

	// The first look at the host's CA store takes long, the next ones do not.
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var asked atomic.Bool
	hook := func() {
		if asked.CompareAndSwap(false, true) {
			entered <- struct{}{}
			<-release
		}
	}
	t.Cleanup(func() { onHostRoots.Store(nil) })
	onHostRoots.Store(&hook)

	removed := make(chan error, 1)
	go func() { removed <- m.RemoveTunnel(web) }()
	select {
	case <-entered:
	case err := <-removed:
		removed <- err
		asked.Store(true)
	}

	_, err = m.AddTunnel(web)
	require.NoError(t, err)
	close(release)
	require.NoError(t, <-removed)

	assert.NotNil(t, m.Get("77-sw-8080-http"))
	assert.Equal(t, []string{"77-sw-8080-http"}, fileProxyNames(t, m))
}

// The same at the closest: the later add comes between the removal's two steps.
// Only an add that has written its entry keeps it. Otherwise what stands there is
// the entry to be removed, and stays for good if that add fails.
func TestRemovalAndLaterClaim(t *testing.T) {
	for _, written := range []bool{true, false} {
		m := newCapabilityTestManager(t)
		stubFrpc(t, m)
		web := appTunnel("sw", 8080, HTTP)
		_, err := m.AddTunnel(web)
		require.NoError(t, err)

		frpcConfigMu.Lock()
		removed := make(chan error, 1)
		go func() { removed <- m.RemoveTunnel(web) }()
		dropped := assert.Eventually(t, func() bool { return m.Get("77-sw-8080-http") == nil }, 5*time.Second, time.Millisecond)
		m.tunnelsLock.Lock()
		m.activeTunnelConfigs["77-sw-8080-http"] = &Tunnel{Config: web, written: written}
		m.tunnelsLock.Unlock()
		frpcConfigMu.Unlock()
		require.True(t, dropped)
		require.NoError(t, <-removed)

		if written {
			assert.Equal(t, []string{"77-sw-8080-http"}, fileProxyNames(t, m))
		} else {
			assert.Empty(t, fileProxyNames(t, m))
		}
	}
}

// Without a client a removal changes the config and starts none.
func TestRemoveTunnelWithoutClient(t *testing.T) {
	m := newCapabilityTestManager(t)
	calls, failFile := stubFrpc(t, m)
	web := appTunnel("sw", 8080, HTTP)
	m.configBuilder.AddTunnelConfig(web)
	require.NoError(t, os.WriteFile(failFile, nil, 0o600)) // no client answers a reload

	require.NoError(t, m.RemoveTunnel(web))
	assert.Empty(t, fileProxyNames(t, m))
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, calls())
	assert.False(t, m.supervising.Load())
}
