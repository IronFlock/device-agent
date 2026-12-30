package apps

import (
	"context"
	"testing"

	"reagent/common"
	"reagent/config"
	containerpkg "reagent/container"
	"reagent/messenger/topics"
	"reagent/store"
	"reagent/testutil/fakes"
	"reagent/testutil/mocks"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// An app that is not on the device is downloaded in its newest release. That
// is another one than its installation names when a release was published
// after the app was requested for the device (a device that was offline
// then). The device runs what it pulled and reports that release, as after an
// update. Helpers from app_images_test.go.
// =============================================================================

// firstInstallHarness is imgHarness with the messenger: the app is not on the
// device, and its installation names version.
func firstInstallHarness(t *testing.T, version string) (*StateMachine, *mocks.Container, *store.AppStore, *fakes.Messenger, *config.Config, *common.App) {
	t.Helper()
	sm, mc, st, msg, cfg := wiredRunBuildSM(t)
	imgConfig(cfg)

	seed := imgPayload(cfg, version, version)
	seed.CurrentState = common.REMOVED
	app, err := st.AddApp(seed)
	require.NoError(t, err)
	app.StateLock.Lock()
	app.Version = version
	app.ReleaseKey = seed.ReleaseKey
	app.StateLock.Unlock()
	return sm, mc, st, msg, cfg, app
}

// presentReport is the report of PRESENT the backend got, nil when none.
func presentReport(msg *fakes.Messenger) common.Dict {
	var report common.Dict
	for _, call := range msg.GetCallCalls() {
		if call.Topic != topics.SetActualAppOnDeviceState || len(call.Args) == 0 {
			continue
		}
		if dict, ok := call.Args[0].(common.Dict); ok && dict["state"] == common.PRESENT {
			report = dict
		}
	}
	return report
}

func TestFirstDownloadOfANewerReleaseIsReported(t *testing.T) {
	sm, mc, st, msg, cfg, app := firstInstallHarness(t, "1.0.0")
	// requested at 1.0.0 (release 101), 2.0.0 (release 202) published since
	payload := imgPayload(cfg, "1.0.0", "2.0.0")
	payload.CurrentState = common.REMOVED
	payload.PresentImageName = "prod_1953_myapp:1.0.0"
	payload.NewImageName = "prod_1953_myapp:2.0.0"
	no, yes := false, true
	payload.Privileged = &no
	payload.NewPrivileged = &yes
	imgStore(t, st, payload)

	mc.EXPECT().HandleRegistryLogins(mock.Anything).Return(nil).Once()
	mc.EXPECT().Pull(mock.Anything, imgIndex("2.0.0"), mock.Anything).Return(fwdDockerStream(), nil).Once()
	fwdAllowLogs(mc)

	require.NoError(t, sm.pullApp(payload, app))

	assert.Equal(t, "2.0.0", app.Version, "the app is what was pulled")
	assert.EqualValues(t, 202, app.ReleaseKey)

	report := presentReport(msg)
	require.NotNil(t, report, "the PRESENT report")
	assert.EqualValues(t, 202, report["release_key"], "the release the device has now")
	assert.Equal(t, common.PENDING_REMOTE_CONFIRMATION, report["updateStatus"], "the backend stores the release only with this")
	assert.Equal(t, common.COMPLETED, app.UpdateStatus, "reported once")

	// The stored requested state starts the app offline: with 2.0.0.
	stored := imgStored(t, st)
	assert.Equal(t, "2.0.0", stored.PresentVersion)
	assert.Equal(t, "2.0.0", stored.NewestVersion)
	assert.Equal(t, "prod_1953_myapp:2.0.0", stored.PresentImageName)
	require.NotNil(t, stored.Privileged)
	assert.True(t, *stored.Privileged, "the privileged access of the release that is installed")
	assert.Equal(t, imgIndex("2.0.0"), stored.InstalledImage)
	assert.Equal(t, "2.0.0", stored.InstalledImageVersion)
}

func TestFirstDownloadOfTheNamedReleaseIsNoUpdate(t *testing.T) {
	sm, mc, st, msg, cfg, app := firstInstallHarness(t, "2.0.0")
	payload := imgPayload(cfg, "2.0.0", "2.0.0")
	payload.CurrentState = common.REMOVED
	payload.PresentImageName = "prod_1953_myapp:2.0.0"
	payload.NewImageName = "prod_1953_myapp:2.0.0"
	imgStore(t, st, payload)

	mc.EXPECT().HandleRegistryLogins(mock.Anything).Return(nil).Once()
	mc.EXPECT().Pull(mock.Anything, imgIndex("2.0.0"), mock.Anything).Return(fwdDockerStream(), nil).Once()
	fwdAllowLogs(mc)

	require.NoError(t, sm.pullApp(payload, app))

	assert.Equal(t, "2.0.0", app.Version)
	assert.EqualValues(t, 101, app.ReleaseKey, "the release the installation names")
	report := presentReport(msg)
	require.NotNil(t, report, "the PRESENT report")
	assert.NotEqual(t, common.PENDING_REMOTE_CONFIRMATION, report["updateStatus"])
}

// The platform names no release of the newest version (0): nothing to report,
// but the app is still what was pulled.
func TestFirstDownloadWithoutAReleaseKeyReportsNone(t *testing.T) {
	sm, mc, st, msg, cfg, app := firstInstallHarness(t, "1.0.0")
	payload := imgPayload(cfg, "1.0.0", "2.0.0")
	payload.CurrentState = common.REMOVED
	payload.NewReleaseKey = 0
	imgStore(t, st, payload)

	mc.EXPECT().HandleRegistryLogins(mock.Anything).Return(nil).Once()
	mc.EXPECT().Pull(mock.Anything, imgOwn("2.0.0"), mock.Anything).Return(fwdDockerStream(), nil).Once()
	fwdAllowLogs(mc)

	require.NoError(t, sm.pullApp(payload, app))

	assert.Equal(t, "2.0.0", app.Version)
	assert.EqualValues(t, 101, app.ReleaseKey)
	report := presentReport(msg)
	require.NotNil(t, report, "the PRESENT report")
	assert.NotEqual(t, common.PENDING_REMOTE_CONFIRMATION, report["updateStatus"])
	assert.Equal(t, "2.0.0", imgStored(t, st).PresentVersion)
}

// The start of an app that is not on the device: the image of the newest
// release is pulled, and the container gets that image, not the tag of the
// version the installation named, which was never pulled.
func TestStartAfterTheFirstDownloadOfANewerRelease(t *testing.T) {
	sm, mc, st, msg, cfg, app := firstInstallHarness(t, "1.0.0")
	payload := imgPayload(cfg, "1.0.0", "2.0.0")
	payload.CurrentState = common.REMOVED
	payload.PresentImageName = "prod_1953_myapp:1.0.0"
	payload.NewImageName = "prod_1953_myapp:2.0.0"
	no, yes := false, true
	payload.Privileged = &no
	payload.NewPrivileged = &yes
	imgStore(t, st, payload)

	onDevice := map[string]bool{}
	mc.EXPECT().GetImage(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, repository string, tag string) (containerpkg.ImageResult, error) {
			if !onDevice[repository+":"+tag] {
				return containerpkg.ImageResult{}, imageNotFound()
			}
			return containerpkg.ImageResult{ID: "sha256:local"}, nil
		}).Maybe()
	mc.EXPECT().HandleRegistryLogins(mock.Anything).Return(nil).Once()
	mc.EXPECT().Pull(mock.Anything, imgIndex("2.0.0"), mock.Anything).
		Run(func(_ context.Context, ref string, _ containerpkg.PullOptions) { onDevice[ref] = true }).
		Return(fwdDockerStream(), nil).Once()
	fwdAllowLogs(mc)

	containerConfig, hostConfig, err := sm.computeContainerConfigs(payload, app)
	require.NoError(t, err)
	assert.Equal(t, imgIndex("2.0.0"), containerConfig.Image)
	assert.True(t, hostConfig.Privileged, "the privileged access of the release that runs")

	report := presentReport(msg)
	require.NotNil(t, report, "the PRESENT report")
	assert.EqualValues(t, 202, report["release_key"])
	assert.Equal(t, common.PENDING_REMOTE_CONFIRMATION, report["updateStatus"])
}

// A compose app: the definition that was pulled is the one the payload names
// as the present one. Only where that is the newest release's is the newest
// release what the device has.
func TestComposeDownloadIsTheNewestOnlyWithItsDefinition(t *testing.T) {
	newest := map[string]interface{}{"services": map[string]interface{}{"web": map[string]interface{}{"image": "web:2"}}}
	older := map[string]interface{}{"services": map[string]interface{}{"web": map[string]interface{}{"image": "web:1"}}}

	pulled := func(t *testing.T, present, definition map[string]interface{}) (*common.App, common.Dict) {
		t.Helper()
		sm, _, st, msg, cfg, app := firstInstallHarness(t, "1.0.0")
		payload := imgPayload(cfg, "1.0.0", "2.0.0")
		payload.CurrentState = common.REMOVED
		payload.DockerCompose = present
		payload.NewDockerCompose = definition
		imgStore(t, st, payload)

		pulledNewest := payload.NewDockerCompose != nil && composeDefinitionsEqual(payload.DockerCompose, payload.NewDockerCompose)
		require.NoError(t, sm.presentAfterPull(payload, app, pulledNewest))
		return app, presentReport(msg)
	}

	t.Run("the newest release's definition", func(t *testing.T) {
		app, report := pulled(t, newest, map[string]interface{}{"services": map[string]interface{}{"web": map[string]interface{}{"image": "web:2"}}})
		assert.Equal(t, "2.0.0", app.Version)
		require.NotNil(t, report)
		assert.EqualValues(t, 202, report["release_key"])
		assert.Equal(t, common.PENDING_REMOTE_CONFIRMATION, report["updateStatus"])
	})

	t.Run("the definition of the release the installation names", func(t *testing.T) {
		app, report := pulled(t, older, newest)
		assert.Equal(t, "1.0.0", app.Version)
		require.NotNil(t, report)
		assert.NotEqual(t, common.PENDING_REMOTE_CONFIRMATION, report["updateStatus"])
	})

	t.Run("the newest release is a single image", func(t *testing.T) {
		app, report := pulled(t, older, nil)
		assert.Equal(t, "1.0.0", app.Version)
		require.NotNil(t, report)
		assert.NotEqual(t, common.PENDING_REMOTE_CONFIRMATION, report["updateStatus"])
	})
}
