package apps

import (
	"context"
	"errors"
	"fmt"
	"reagent/common"
	"reagent/errdefs"
	"reflect"
)

// pullComposeImages downloads the given services' images (all services when
// none are given) via `docker compose pull`, streaming the CLI output to the
// app's PROD log topic. ctx must be the context registered as the app's
// cancelable compose transition (registerComposeTransitionCancel): a cancel
// kills the CLI process, and the kill surfaces as a canceled stream so
// RequestAppState unwinds the transition as canceled rather than marking the
// app FAILED. Callers must register BEFORE publishing DOWNLOADING — the cloud
// may answer that state with a cancel at any moment, and a cancel arriving
// before registration would be lost while the pull keeps running.
func (sm *StateMachine) pullComposeImages(ctx context.Context, payload common.TransitionPayload, dockerComposePath string, services []string) error {
	compose := sm.Container.Compose()

	pullOutput, pullCmd, err := compose.PullContext(ctx, dockerComposePath, services...)
	if err != nil {
		return composeTransitionErr(ctx, err)
	}

	_, err = sm.LogManager.StreamLogsChannel(pullOutput, payload.ContainerName.Prod)
	if err != nil {
		return composeTransitionErr(ctx, err)
	}

	err = pullCmd.Wait()
	if err != nil {
		return composeTransitionErr(ctx, err)
	}

	// Images pinned by digest arrive untagged; see tagPinnedImages.
	sm.tagPinnedImages(dockerComposePath)

	return nil
}

func (sm *StateMachine) pullComposeApp(payload common.TransitionPayload, app *common.App) error {
	topicForLogStream := payload.ContainerName.Prod

	err := sm.LogManager.ClearLogHistory(topicForLogStream)
	if err != nil {
		return err
	}

	// Fail a definition this device can never run before pulling anything.
	err = sm.validateComposeForDevice(payload.DockerCompose, topicForLogStream)
	if err != nil {
		return err
	}

	// Register the cancelable pull context before publishing DOWNLOADING; see
	// pullComposeImages.
	ctx, cancel := context.WithCancel(context.Background())
	sm.registerComposeTransitionCancel(payload.Stage, payload.AppKey, cancel)
	defer func() {
		sm.clearComposeTransitionCancel(payload.Stage, payload.AppKey)
		cancel()
	}()

	err = sm.setState(app, common.DOWNLOADING)
	if err != nil {
		return err
	}

	compose := sm.Container.Compose()

	// TODO: make sure that folder exists so that compose can be started, make a different folder for PROD apps
	dockerComposePath, err := sm.SetupComposeFiles(payload, app, false)
	if err != nil {
		return err
	}

	if !compose.Supported() {
		message := "Docker Compose is not supported for this device"
		writeErr := sm.LogManager.Write(topicForLogStream, message)
		if writeErr != nil {
			return writeErr
		}
		return errdefs.DockerComposeNotSupported(errors.New("docker compose is not supported"))
	}

	err = sm.teardownComposeProject(payload, app, dockerComposePath)
	if err != nil {
		return err
	}

	err = sm.HandleRegistryLoginsWithDefault(payload)
	if err != nil {
		writeErr := sm.LogManager.Write(topicForLogStream, err.Error())
		if writeErr != nil {
			return writeErr
		}
		return err
	}

	sm.warnUncredentialedComposeRegistries(payload, payload.DockerCompose, topicForLogStream)

	err = sm.pullComposeImages(ctx, payload, dockerComposePath, nil)
	if err != nil {
		return err
	}

	buildMessage := "Compose Image Installed successfully"
	err = sm.LogManager.Write(topicForLogStream, buildMessage)
	if err != nil {
		return err
	}

	// The definition that was pulled is the newest release's where the two are
	// the same (for an app that is not on the device the platform hands the
	// newest one, where that is a compose release).
	pulledNewest := payload.NewDockerCompose != nil && composeDefinitionsEqual(payload.DockerCompose, payload.NewDockerCompose)
	return sm.presentAfterPull(payload, app, pulledNewest)
}

// composeDefinitionsEqual tells whether two compose definitions of a payload
// say the same.
func composeDefinitionsEqual(a, b map[string]interface{}) bool {
	return reflect.DeepEqual(a, b)
}

// presentAfterPull ends a download: the app is PRESENT. A download gets the
// newest release (pulledNewest: and nothing else), which is another one than
// the installation names when a release was published after the app was
// requested for the device, such as for a device that was offline then. The
// device then runs the newest one, and says so the way an update does: the
// version and release are the app's from here on, the report of PRESENT
// carries the release (PENDING_REMOTE_CONFIRMATION), and the stored requested
// state names the version as the present one. Without that the app was
// started with the tag of the old version, which was never pulled, and the
// platform went on showing the old release.
func (sm *StateMachine) presentAfterPull(payload common.TransitionPayload, app *common.App, pulledNewest bool) error {
	installedOther := pulledNewest && payload.Stage == common.PROD &&
		payload.NewestVersion != "" && payload.NewestVersion != payload.PresentVersion
	if installedOther {
		app.StateLock.Lock()
		app.Version = payload.NewestVersion
		// A platform that names no release of the newest version gets no
		// report of one; the app still starts with what was pulled.
		if payload.NewReleaseKey != 0 {
			app.ReleaseKey = payload.NewReleaseKey
			app.UpdateStatus = common.PENDING_REMOTE_CONFIRMATION
		}
		app.StateLock.Unlock()
	}

	err := sm.setState(app, common.PRESENT)
	if err != nil {
		return err
	}

	if installedOther {
		return sm.persistPostUpdateRequestedState(payload, app)
	}
	return nil
}

func (sm *StateMachine) pullApp(payload common.TransitionPayload, app *common.App) error {
	if payload.DockerCompose != nil {
		return sm.pullComposeApp(payload, app)
	}

	if payload.Stage == common.DEV {
		// cannot pull dev apps from registry
		return errors.New("cannot pull dev apps")
	}

	err := sm.LogManager.ClearRemote(payload.ContainerName.Prod)
	if err != nil {
		return err
	}

	initMessage := fmt.Sprintf("Initialising download for the app: %s...", payload.AppName)
	err = sm.LogManager.Write(payload.ContainerName.Prod, initMessage)
	if err != nil {
		return err
	}

	err = sm.LogManager.ClearLogHistory(payload.ContainerName.Prod)
	if err != nil {
		return err
	}

	// Need to authenticate to private registry to determine proper privileges to pull the app
	err = sm.HandleRegistryLoginsWithDefault(payload)
	if err != nil {
		writeErr := sm.LogManager.Write(payload.ContainerName.Prod, err.Error())
		if writeErr != nil {
			return writeErr
		}
		return err
	}

	// Pulled by tag, with no platform named: where the name is an image
	// index, Docker chooses the image of its own platform. DOWNLOADING once
	// the first pull has started.
	downloading := false
	pulled, streamErr := sm.pullProdImage(payload, payload.NewestVersion, func() error {
		if downloading {
			return nil
		}
		downloading = true
		return sm.setState(app, common.DOWNLOADING)
	})
	if streamErr != nil {
		if errdefs.IsDockerStreamCanceled(streamErr) {
			pullMessage := "The app download was canceled"
			writeErr := sm.LogManager.Write(payload.ContainerName.Prod, pullMessage)
			if writeErr != nil {
				return writeErr
			}
			// this error will not cause a failed state and is handled upstream
			return streamErr
		}

		return streamErr
	}
	sm.rememberInstalledImage(payload, payload.NewestVersion, pulled)

	pullMessage := fmt.Sprintf("Succesfully installed the app: %s (Version: %s)", payload.AppName, payload.NewestVersion)
	writeErr := sm.LogManager.Write(payload.ContainerName.Prod, pullMessage)
	if writeErr != nil {
		return writeErr
	}

	// The image of NewestVersion was pulled; it is the newest release where
	// that is a single-image one.
	return sm.presentAfterPull(payload, app, payload.NewDockerCompose == nil)
}
