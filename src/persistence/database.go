package persistence

import (
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reagent/common"
	"reagent/config"
	"reagent/errdefs"
	"reagent/messenger"
	"reagent/safe"
	"reagent/system"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	_ "modernc.org/sqlite"
)

type AppStateDatabase struct {
	db          *sql.DB
	config      *config.Config
	updateQueue chan func()
	unsynced    atomic.Bool // see Unsynced
}

const (
	driver      = "sqlite"
	cacheShared = "cache=shared"
	busyTimeout = "_busy_timeout=2500"
	journalMode = "_journal_mode=WAL"
	//syncOff     = "_synchronous=OFF"
	maxOpenConn = 1
)

func NewSQLiteDb(config *config.Config) (*AppStateDatabase, error) {
	databaseFileName := config.CommandLineArguments.DatabaseFileName

	firstLetter := databaseFileName[0:1]

	if firstLetter != "/" && firstLetter != "." && runtime.GOOS != "windows" {
		databaseFileName += "./"
	}

	connectionString := fmt.Sprintf("%s?%s&%s&%s", databaseFileName, cacheShared, busyTimeout, journalMode)
	log.Debug().Msgf("Setup database with %s as connection string", connectionString)
	db, err := sql.Open(driver, connectionString)
	if err != nil {
		return nil, err
	}

	// SQLite cannot handle concurrent reads/writes, so we limit sqlite to one connection. https://github.com/mattn/go-sqlite3/issues/274
	// will not effect performance noticably, even for large amounts of operations: https://stackoverflow.com/questions/35804884/sqlite-concurrent-writing-performance/35805826
	db.SetMaxOpenConns(maxOpenConn)

	return &AppStateDatabase{db: db, config: config, updateQueue: make(chan func())}, nil
}

func (sqlite *AppStateDatabase) Close() error {
	return sqlite.db.Close()
}

//go:embed update-scripts/*
var scriptFiles embed.FS

const scriptsDir = "update-scripts"

func (sqlite *AppStateDatabase) QueueTask(task func()) {
	safe.Go(func() {
		sqlite.updateQueue <- task
	})
}

// The mark is SQLite's user_version, a number in the header of the database
// file. A database from before the mark existed has 0 there (see
// loadUnsynced). An agent that does not know the mark ignores it.
const (
	unsyncedVersion = 1
	syncedVersion   = 2
)

// queryHasAppRows tells whether the database ever held an app.
const queryHasAppRows = `SELECT EXISTS (SELECT 1 FROM AppStates)
	OR EXISTS (SELECT 1 FROM RequestedAppStates)
	OR EXISTS (SELECT 1 FROM AppStateHistory)`

// loadUnsynced reads the mark, and sets it in a database without tables. It
// runs before the tables are created: a crash in between leaves a database
// without tables, which gets the mark at the next start.
//
// A database without a mark is synced when it holds an app. Without any app, it
// may never have been synced: it gets the mark too, and the next list, even an
// empty one, ends it.
func (sqlite *AppStateDatabase) loadUnsynced() error {
	// Until the database says otherwise: a kept container does less harm than
	// a removed one.
	sqlite.unsynced.Store(true)

	var tables, version int
	var hasAppRows bool
	if err := sqlite.db.QueryRow("SELECT count(*) FROM sqlite_master").Scan(&tables); err != nil {
		return err
	}
	if tables == 0 {
		return sqlite.setUserVersion(unsyncedVersion)
	}
	if err := sqlite.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == 0 {
		if err := sqlite.db.QueryRow(queryHasAppRows).Scan(&hasAppRows); err != nil {
			return err
		}
		if !hasAppRows {
			return sqlite.setUserVersion(unsyncedVersion)
		}
	}
	sqlite.unsynced.Store(version == unsyncedVersion)
	return nil
}

func (sqlite *AppStateDatabase) setUserVersion(version int) error {
	_, err := sqlite.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)) // takes no parameters
	return err
}

func (sqlite *AppStateDatabase) Unsynced() bool {
	return sqlite.unsynced.Load()
}

func (sqlite *AppStateDatabase) MarkSynced() error {
	if !sqlite.unsynced.Load() {
		return nil
	}
	if err := sqlite.setUserVersion(syncedVersion); err != nil {
		return err
	}
	sqlite.unsynced.Store(false)
	return nil
}

func (sqlite *AppStateDatabase) Init() error {
	// Not fatal: the agent must start and connect without it.
	markErr := sqlite.loadUnsynced()
	if markErr != nil {
		log.Warn().Err(markErr).Msg("Failed to read or set the mark of an unsynced database; trying to set it once the tables exist")
	}

	scriptFiles, err := fs.ReadDir(scriptFiles, scriptsDir)
	if err != nil {
		return err
	}

	for _, file := range scriptFiles {
		fileName := file.Name()
		log.Debug().Msgf("Executing Database script: %s", fileName)

		filePath := scriptsDir + "/" + fileName
		if strings.Contains(fileName, "single-") {
			err := sqlite.execute(filePath) // ignore error for single run scripts
			// Only log warning if it's not a "duplicate column" error (expected for already-executed scripts)
			if err != nil && !strings.Contains(err.Error(), "duplicate column") {
				log.Warn().Err(err).Msgf("Failed to execute %s database script", fileName)
			}
		} else {
			err := sqlite.execute(filePath)
			if err != nil {
				return err
			}
		}

	}

	// Without the mark, the next start would count the new tables as synced.
	if markErr != nil {
		if err := sqlite.setUserVersion(unsyncedVersion); err != nil {
			log.Error().Err(err).Msg("Failed to mark the database as unsynced; orphaned containers are kept until the next sync with the backend, but a restart before it may remove them")
		}
	}

	safe.Go(func() {
		for task := range sqlite.updateQueue {
			task()
		}
	})

	return nil
}

func (ast *AppStateDatabase) UpsertAppState(app *common.App, newState common.AppState) (common.Timestamp, error) {
	app.StateLock.Lock()

	selectStatement, err := ast.db.Prepare(QuerySelectCurrentAppStateByKeyAndStage)
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}

	rows, err := selectStatement.Query(app.AppKey, app.Stage)
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}
	hasResult := rows.Next() // only get first result since there should only be one

	if !hasResult {
		err := rows.Close()
		if err != nil {
			app.StateLock.Unlock()
			return "", err
		}

		app.StateLock.Unlock()
		return ast.insertAppState(app)
	}

	var curName string
	var curState string
	var curVersion string
	var curReleaseKey uint64
	err = rows.Scan(&curName, &curState, &curVersion, &curReleaseKey)
	if err != nil {
		app.StateLock.Unlock()
		return "", rows.Close()
	}

	// The name counts too: the backend renamed the app behind this key (a
	// reused key after a backend reset), and the orphan sweep derives the
	// expected container name from this row.
	if curName == app.AppName && curState == string(newState) && curVersion == app.Version && curReleaseKey == app.ReleaseKey {
		err := rows.Close()
		if err != nil {
			app.StateLock.Unlock()
			return "", err
		}

		// Silently do nothing if state is already the same
		app.StateLock.Unlock()
		return "", nil
	}

	err = rows.Close()
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}

	// First add new entry in history
	insertStatement, err := ast.db.Prepare(QueryInsertAppStateHistoryEntry) // Prepare statement.
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}

	historyTimestamp := time.Now().Format(time.RFC3339)
	_, err = insertStatement.Exec(app.AppName, app.AppKey, app.Version, app.ReleaseKey, app.Stage, curState, historyTimestamp)
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}

	err = insertStatement.Close()
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}

	// Update current app state
	updateStatement, err := ast.db.Prepare(QueryUpdateAppStateByAppKeyAndStage) // Prepare statement.
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}
	_, err = updateStatement.Exec(app.AppName, newState, app.Version, app.ReleaseKey, app.AppKey, app.Stage)
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}

	err = updateStatement.Close()
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}

	// Update RequestedAppState
	// if true: when it reconnects, it can try to let the database know it is now a different version as the remote database
	// note: this is only neccessary because we do not force users to update to the latest version
	// The database will then check if this version is actually the latest version, if not it will request another update
	//
	// Only these columns: a list of ports (or anything else) that the platform
	// sends at this moment is stored without the StateLock, and writing the
	// whole row back as it was read before would undo it.
	result, err := ast.db.Exec(QueryUpdateRequestedAppStateCurrentStateByAppKeyAndStage, newState, app.Version, app.ReleaseKey, app.RequestedState, app.AppKey, app.Stage)
	if err != nil {
		app.StateLock.Unlock()
		return "", err
	}
	if updated, err := result.RowsAffected(); err == nil && updated == 0 {
		log.Debug().Msgf("Requested app state for %d (%s) was not found\n", app.AppKey, app.Stage)
	}

	timestamp := common.Timestamp(historyTimestamp)

	app.StateLock.Unlock()

	return timestamp, nil
}

func (ast *AppStateDatabase) GetAppState(appKey uint64, stage common.Stage) (*common.App, error) {
	preppedStatement, err := ast.db.Prepare(QuerySelectAppStateByAppKeyAndStage)
	if err != nil {
		return &common.App{}, err
	}

	rows, err := preppedStatement.Query(appKey, stage)
	if err != nil {
		return &common.App{}, err
	}

	hasRow := rows.Next()
	if !hasRow {
		if err != nil {
			_ = rows.Close()
			return &common.App{}, err
		}

		_ = rows.Close()
		return nil, nil
	}

	app := &common.App{}
	err = rows.Scan(&app.AppName, &app.AppKey, &app.Version, &app.ReleaseKey, &app.Stage, &app.CurrentState, &app.LastUpdated)
	if err != nil {
		_ = rows.Close()
		return &common.App{}, err
	}

	err = rows.Close()
	if err != nil {
		return &common.App{}, err
	}

	requestedState, err := ast.GetRequestedState(app.AppKey, app.Stage)
	if err == nil {
		// neccessary to update remote app state (need to know e.g. who to publish updates to)
		app.RequestorAccountKey = requestedState.RequestorAccountKey
		app.RequestedState = requestedState.RequestedState
	}

	return app, nil
}

func (ast *AppStateDatabase) GetAppStates() ([]*common.App, error) {
	rows, err := ast.db.Query(QuerySelectAllAppStates)
	if err != nil {
		return nil, err
	}

	apps := []*common.App{}
	for rows.Next() {
		app := &common.App{}
		err = rows.Scan(&app.AppName, &app.AppKey, &app.Version, &app.ReleaseKey, &app.Stage, &app.CurrentState, &app.LastUpdated)
		if err != nil {
			return nil, err
		}

		apps = append(apps, app)
	}

	err = rows.Close()
	if err != nil {
		return nil, err
	}

	requestedStates, err := ast.GetRequestedStates()
	if err != nil {
		return nil, err
	}

	for _, requestedState := range requestedStates {
		for appIndex := range apps {
			app := apps[appIndex]

			if app.AppKey == requestedState.AppKey && app.Stage == requestedState.Stage {
				// neccessary to update remote app state (need to know e.g. who to publish updates to)
				app.RequestorAccountKey = requestedState.RequestorAccountKey
				app.RequestedState = requestedState.RequestedState
			}

		}
	}

	return apps, nil
}

// insertAppState inserts a new AppState entry into the database and returns the timestamp
func (ast *AppStateDatabase) insertAppState(app *common.App) (common.Timestamp, error) {
	insertStatement, err := ast.db.Prepare(QueryInsertAppStateEntry) // Prepare statement.
	if err != nil {
		return "", err
	}

	defer func() { _ = insertStatement.Close() }()

	timestamp := time.Now().Format(time.RFC3339)

	app.StateLock.Lock()
	appName := app.AppName
	appKey := app.AppKey
	version := app.Version
	releaseKey := app.ReleaseKey
	stage := app.Stage
	currentState := app.CurrentState
	app.StateLock.Unlock()

	_, err = insertStatement.Exec(appName, appKey, version, releaseKey, stage, currentState, timestamp)
	if err != nil {
		return "", err
	}

	return common.Timestamp(timestamp), nil
}

func (ast *AppStateDatabase) UpdateDeviceStatus(status messenger.DeviceStatus) error {
	return ast.updateDeviceState(status, "")
}

func (ast *AppStateDatabase) UpdateNetworkInterface(intf system.NetworkInterface) error {
	return ast.updateDeviceState("", intf)
}

func (ast *AppStateDatabase) GetRequestedStates() ([]common.TransitionPayload, error) {
	rows, err := ast.db.Query(QuerySelectAllRequestedStates)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	payloads := []common.TransitionPayload{}
	for rows.Next() {
		var appName string
		var appKey uint64
		// var deviceToAppKey uint64
		var requestorAccountKey uint64
		var deviceOwnerAccountKey uint64
		var releaseKey uint64
		var requestUpdate bool
		var newReleaseKey uint64
		var stage common.Stage
		var version string
		var presentVersion string
		var newestVersion string
		var environmentVariablesString string
		var environmentTemplateString *string
		var portsString *string
		var dockerComposeString *string
		var newDockerComposeString *string
		var privileged *bool
		var newPrivileged *bool
		var currentState common.AppState
		var requestedState common.AppState

		err = rows.Scan(&appName, &appKey, &stage, &version, &presentVersion, &newestVersion, &currentState, &requestedState, &requestorAccountKey, &deviceOwnerAccountKey, &releaseKey, &newReleaseKey, &requestUpdate, &environmentVariablesString, &environmentTemplateString, &portsString, &dockerComposeString, &newDockerComposeString, &privileged, &newPrivileged)
		if err != nil {
			return nil, err
		}

		payload := common.BuildTransitionPayload(appKey, appName, requestorAccountKey, stage, currentState, requestedState, releaseKey, newReleaseKey, ast.config)
		payload.DeviceOwnerAccountKey = deviceOwnerAccountKey
		payload.Version = version
		payload.NewestVersion = newestVersion
		payload.PresentVersion = presentVersion
		payload.RequestUpdate = requestUpdate
		payload.Privileged = privileged
		payload.NewPrivileged = newPrivileged

		environmentVariables := make(map[string]interface{})
		if environmentVariablesString != "" {
			err := json.Unmarshal([]byte(environmentVariablesString), &environmentVariables)
			if err != nil {
				return nil, err
			}

			payload.EnvironmentVariables = environmentVariables
		}

		environmentTemplate := make(map[string]interface{})
		if environmentTemplateString != nil && *environmentTemplateString != "" {
			err := json.Unmarshal([]byte(*environmentTemplateString), &environmentTemplate)
			if err != nil {
				return nil, err
			}

			payload.EnvironmentTemplate = environmentTemplate
		}

		var ports []interface{}
		if portsString != nil && *portsString != "" {
			err := json.Unmarshal([]byte(*portsString), &ports)
			if err != nil {
				return nil, err
			}

			payload.Ports = ports
		}

		dockerCompose := make(map[string]interface{})
		if dockerComposeString != nil && *dockerComposeString != "" {
			err := json.Unmarshal([]byte(*dockerComposeString), &dockerCompose)
			if err != nil {
				return nil, err
			}

			payload.DockerCompose = dockerCompose
		}

		newDockerCompose := make(map[string]interface{})
		if newDockerComposeString != nil && *newDockerComposeString != "" {
			err := json.Unmarshal([]byte(*newDockerComposeString), &newDockerCompose)
			if err != nil {
				return nil, err
			}

			payload.NewDockerCompose = newDockerCompose
		}

		payloads = append(payloads, payload)
	}
	// done with the rows before the next query: one connection
	_ = rows.Close()

	names := ast.requestedImageNames()
	installed := ast.installedImages()
	for i := range payloads {
		key := imageNamesKey{payloads[i].AppKey, payloads[i].Stage}
		payloads[i].PresentImageName = names[key][0]
		payloads[i].NewImageName = names[key][1]
		payloads[i].InstalledImage = installed[key][0]
		payloads[i].InstalledImageVersion = installed[key][1]
	}

	return payloads, nil
}

func (ast *AppStateDatabase) GetRequestedState(aKey uint64, aStage common.Stage) (common.TransitionPayload, error) {
	preppedStatement, err := ast.db.Prepare(QuerySelectRequestedStateByAppKeyAndStage)
	if err != nil {
		return common.TransitionPayload{}, err
	}

	rows, err := preppedStatement.Query(aKey, aStage)
	if err != nil {
		return common.TransitionPayload{}, err
	}

	hasResult := rows.Next() // only get first result
	if !hasResult {
		// No row, or a read that failed: only the first is ErrNotFound.
		err := errors.Join(rows.Err(), rows.Close())
		if err != nil {
			return common.TransitionPayload{}, err
		}

		return common.TransitionPayload{}, fmt.Errorf("no requested state found for app_key: %d with stage: %s: %w", aKey, aStage, errdefs.ErrNotFound)
	}

	var appName string
	var appKey uint64
	var requestorAccountKey uint64
	var deviceOwnerAccountKey uint64
	var requestUpdate bool
	var stage common.Stage
	var version string
	var presentVersion string
	var releaseKey uint64
	var newReleaseKey uint64
	var newestVersion string
	var currentState common.AppState
	var requestedState common.AppState
	var environmentVariablesString string
	var environmentTemplateString *string
	var dockerComposeString *string
	var newDockerComposeString *string
	var portsString *string
	var privileged *bool
	var newPrivileged *bool

	err = rows.Scan(&appName, &appKey, &stage, &version, &presentVersion, &newestVersion, &currentState, &requestedState, &requestorAccountKey, &deviceOwnerAccountKey, &releaseKey, &newReleaseKey, &requestUpdate, &environmentVariablesString, &environmentTemplateString, &portsString, &dockerComposeString, &newDockerComposeString, &privileged, &newPrivileged)
	if err != nil {
		return common.TransitionPayload{}, err
	}

	err = rows.Close()
	if err != nil {
		return common.TransitionPayload{}, err
	}

	payload := common.BuildTransitionPayload(appKey, appName, requestorAccountKey, stage, currentState, requestedState, releaseKey, newReleaseKey, ast.config)
	payload.DeviceOwnerAccountKey = deviceOwnerAccountKey
	payload.Version = version
	payload.NewestVersion = newestVersion
	payload.PresentVersion = presentVersion
	payload.RequestUpdate = requestUpdate
	payload.Privileged = privileged
	payload.NewPrivileged = newPrivileged

	environmentVariables := make(map[string]interface{})
	if environmentVariablesString != "" {
		err := json.Unmarshal([]byte(environmentVariablesString), &environmentVariables)
		if err != nil {
			return common.TransitionPayload{}, err
		}

		payload.EnvironmentVariables = environmentVariables
	}

	environmentTemplate := make(map[string]interface{})
	if environmentTemplateString != nil && *environmentTemplateString != "" {
		err := json.Unmarshal([]byte(*environmentTemplateString), &environmentTemplate)
		if err != nil {
			return common.TransitionPayload{}, err
		}

		payload.EnvironmentTemplate = environmentTemplate
	}

	ports := make([]interface{}, 0)
	if portsString != nil && *portsString != "" {
		err := json.Unmarshal([]byte(*portsString), &ports)
		if err != nil {
			return common.TransitionPayload{}, err
		}

		payload.Ports = ports
	}

	dockerCompose := make(map[string]interface{})
	if dockerComposeString != nil && *dockerComposeString != "" {
		err := json.Unmarshal([]byte(*dockerComposeString), &dockerCompose)
		if err != nil {
			return common.TransitionPayload{}, err
		}

		payload.DockerCompose = dockerCompose
	}

	newDockerCompose := make(map[string]interface{})
	if newDockerComposeString != nil && *newDockerComposeString != "" {
		err := json.Unmarshal([]byte(*newDockerComposeString), &newDockerCompose)
		if err != nil {
			return common.TransitionPayload{}, err
		}

		payload.NewDockerCompose = newDockerCompose
	}

	if err != nil {
		return common.TransitionPayload{}, err
	}

	key := imageNamesKey{payload.AppKey, payload.Stage}
	names := ast.requestedImageNames()[key]
	payload.PresentImageName, payload.NewImageName = names[0], names[1]
	installed := ast.installedImages()[key]
	payload.InstalledImage, payload.InstalledImageVersion = installed[0], installed[1]

	return payload, nil
}

func (ast *AppStateDatabase) BulkUpsertRequestedStateChanges(payloads []common.TransitionPayload) error {
	tx, err := ast.db.Begin()
	if err != nil {
		return err
	}

	for _, payload := range payloads {
		upsertStatement, err := tx.Prepare(QueryUpsertRequestedStateEntry) // Prepare statement.
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		environmentsJSONBytes, err := json.Marshal(payload.EnvironmentVariables)
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		environmentsJSONString := string(environmentsJSONBytes)

		environmentTemplateJSONBytes, err := json.Marshal(payload.EnvironmentTemplate)
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		environmentTemplateJSONString := string(environmentTemplateJSONBytes)

		portsJSONBytes, err := json.Marshal(payload.Ports)
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		portsJSONString := string(portsJSONBytes)

		dockerComposeJSONBytes, err := json.Marshal(payload.DockerCompose)
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		dockerComposeJSONString := string(dockerComposeJSONBytes)

		newDockerComposeJSONBytes, err := json.Marshal(payload.NewDockerCompose)
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		newDockerComposeJSONString := string(newDockerComposeJSONBytes)

		_, err = upsertStatement.Exec(payload.AppName, payload.AppKey, payload.Stage, payload.Version, payload.PresentVersion, payload.NewestVersion,
			payload.CurrentState, payload.RequestedState, payload.RequestorAccountKey, payload.DeviceOwnerAccountKey, payload.ReleaseKey, payload.NewReleaseKey, payload.RequestUpdate, environmentsJSONString, environmentTemplateJSONString, portsJSONString, dockerComposeJSONString, newDockerComposeJSONString, payload.Privileged, payload.NewPrivileged,
			time.Now().Format(time.RFC3339),
		)

		if err != nil {
			_ = tx.Rollback()
			return err
		}

		writeImageNames(tx, payload)
	}

	return tx.Commit()
}

func (ast *AppStateDatabase) UpsertRequestedStateChange(payload common.TransitionPayload) error {
	return ast.upsertRequestedState(QueryUpsertRequestedStateEntry, payload)
}

// UpsertUpdatedRequestedState writes the requested state of an app whose update
// has completed. The port rules stay the ones stored, see
// QueryUpsertUpdatedRequestedStateEntry.
func (ast *AppStateDatabase) UpsertUpdatedRequestedState(payload common.TransitionPayload) error {
	return ast.upsertRequestedState(QueryUpsertUpdatedRequestedStateEntry, payload)
}

func (ast *AppStateDatabase) upsertRequestedState(query string, payload common.TransitionPayload) error {
	upsertStatement, err := ast.db.Prepare(query) // Prepare statement.
	if err != nil {
		return err
	}

	defer func() { _ = upsertStatement.Close() }()

	// if the payload we received from the backend/database does not include a current state
	// // TODO: test if this is still relevant --> I don't think so since we always send full state now
	// if payload.CurrentState == "" {
	// 	app, err := ast.GetAppState(payload.AppKey, payload.Stage)
	// 	if err != nil {
	// 		return err
	// 	}

	// 	payload.CurrentState = app.CurrentState
	// }

	environmentsJSONBytes, err := json.Marshal(payload.EnvironmentVariables)
	if err != nil {
		return err
	}

	environmentsJSONString := string(environmentsJSONBytes)

	environmentTemplateJSONBytes, err := json.Marshal(payload.EnvironmentTemplate)
	if err != nil {
		return err
	}

	environmentTemplateJSONString := string(environmentTemplateJSONBytes)

	portsJSONBytes, err := json.Marshal(payload.Ports)
	if err != nil {
		return err
	}

	portsJSONString := string(portsJSONBytes)

	dockerComposeJSONBytes, err := json.Marshal(payload.DockerCompose)
	if err != nil {
		return err
	}

	dockerComposeJSONString := string(dockerComposeJSONBytes)

	newDockerComposeJSONBytes, err := json.Marshal(payload.NewDockerCompose)
	if err != nil {
		return err
	}

	newDockerComposeJSONString := string(newDockerComposeJSONBytes)

	_, err = upsertStatement.Exec(payload.AppName, payload.AppKey, payload.Stage, payload.Version, payload.PresentVersion, payload.NewestVersion,
		payload.CurrentState, payload.RequestedState, payload.RequestorAccountKey, payload.DeviceOwnerAccountKey, payload.ReleaseKey, payload.NewReleaseKey, payload.RequestUpdate, environmentsJSONString, environmentTemplateJSONString, portsJSONString, dockerComposeJSONString, newDockerComposeJSONString, payload.Privileged, payload.NewPrivileged,
		time.Now().Format(time.RFC3339),
	)

	if err != nil {
		return err
	}

	writeImageNames(ast.db, payload)

	return nil
}

func (ast *AppStateDatabase) ClearAllLogHistory(appName string, appKey uint64, stage common.Stage) error {
	logsBytes, err := json.Marshal([]string{})
	if err != nil {
		return err
	}

	updateStatement, err := ast.db.Prepare(QueryUpdateLogHistoryEntries)
	if err != nil {
		return err
	}

	defer func() { _ = updateStatement.Close() }()

	_, err = updateStatement.Exec(string(logsBytes), appName, appKey, stage)
	if err != nil {
		return err
	}

	return nil
}

func (ast *AppStateDatabase) UpsertLogHistory(appName string, appKey uint64, stage common.Stage, logs []string) error {
	tx, err := ast.db.Begin()
	if err != nil {
		return err
	}

	logsBytes, err := json.Marshal(logs)
	if err != nil {
		return err
	}

	logsString := string(logsBytes)

	upsertStatement, err := tx.Prepare(QueryUpsertLogHistoryEntry)
	if err != nil {
		_ = tx.Rollback()
		return err
	}

	_, err = upsertStatement.Exec(appName, appKey, stage, "APP", logsString)
	if err != nil {
		_ = tx.Rollback()
		return err
	}

	// since we don't have a logtype anymore, have to update all logtypes...
	updateStatement, err := tx.Prepare(QueryUpdateLogHistoryEntries)
	if err != nil {
		_ = tx.Rollback()
		return err
	}

	_, err = updateStatement.Exec(logsString, appName, appKey, stage)
	if err != nil {
		_ = tx.Rollback()
		return err
	}

	return tx.Commit()
}

func (ast *AppStateDatabase) GetAppLogHistory(appName string, appKey uint64, stage common.Stage) ([]string, error) {
	preppedStatement, err := ast.db.Prepare(QuerySelectLogHistoryByAppKeyStageAndType)
	if err != nil {
		return nil, err
	}

	rows, err := preppedStatement.Query(appKey, stage)
	if err != nil {
		return nil, err
	}

	hasResult := rows.Next() // only get first result
	if !hasResult {
		err := rows.Close()
		if err != nil {
			return nil, err
		}

		return nil, fmt.Errorf("no logs found for %d (%s) ", appKey, stage)
	}

	var logsString string

	err = rows.Scan(&logsString)
	if err != nil {
		return nil, err
	}

	err = rows.Close()
	if err != nil {
		return nil, err
	}

	var logsArray []string
	err = json.Unmarshal([]byte(logsString), &logsArray)
	if err != nil {
		return nil, err
	}

	return logsArray, nil
}

func (ast *AppStateDatabase) updateDeviceState(newStatus messenger.DeviceStatus, newInt system.NetworkInterface) error {
	selectStatement, err := ast.db.Prepare(QuerySelectAllDeviceState)
	if err != nil {
		return err
	}

	defer func() { _ = selectStatement.Close() }()

	rows, err := selectStatement.Query()
	if err != nil {
		return err
	}
	hasResult := rows.Next() // only get first result

	if !hasResult {
		err := rows.Close()
		if err != nil {
			return err
		}

		return fmt.Errorf("no device state to update")
	}

	var curInterfaceType string
	var curDeviceStatus string
	err = rows.Scan(&curInterfaceType, &curDeviceStatus)
	if err != nil {
		return err
	}

	if curInterfaceType == string(newInt) {
		err := rows.Close()
		if err != nil {
			return err
		}

		return fmt.Errorf("the current interface is already %s", curInterfaceType)
	}

	if curDeviceStatus == string(newStatus) {
		err := rows.Close()
		if err != nil {
			return err
		}

		return fmt.Errorf("the device status is already %s", curDeviceStatus)
	}

	err = rows.Close()
	if err != nil {
		return err
	}

	// Add new entry in history
	insertStatement, err := ast.db.Prepare(QueryInsertDeviceStateHistoryEntry) // Prepare statement.
	if err != nil {
		return err
	}
	_, err = insertStatement.Exec(curInterfaceType, curDeviceStatus, time.Now().Format(time.RFC3339))
	if err != nil {
		return err
	}

	err = insertStatement.Close()
	if err != nil {
		return err
	}

	// Fallback to the current when value is left out
	var newestStatus string
	var newestInterface string

	if newStatus == "" {
		newestStatus = curDeviceStatus
	} else {
		newestStatus = string(newStatus)
	}

	if newInt == "" {
		newestInterface = curInterfaceType
	} else {
		newestInterface = string(newInt)
	}

	// Update current state
	updateStatement, err := ast.db.Prepare(QueryUpdateDeviceState) // Prepare statement.
	if err != nil {
		return err
	}
	_, err = updateStatement.Exec(newestStatus, newestInterface)
	if err != nil {
		return err
	}

	err = updateStatement.Close()
	if err != nil {
		return err
	}

	return nil
}

func (ast *AppStateDatabase) DeleteAppState(appKey uint64, stage common.Stage) error {
	deleteStatement, err := ast.db.Prepare(QueryDeleteAppStateByAppKeyAndStage)
	if err != nil {
		return err
	}
	defer func() { _ = deleteStatement.Close() }()

	_, err = deleteStatement.Exec(appKey, stage)
	if err != nil {
		return err
	}

	log.Debug().Msgf("Deleted app state for app_key=%d, stage=%s from database", appKey, stage)
	return nil
}

func (ast *AppStateDatabase) DeleteRequestedState(appKey uint64, stage common.Stage) error {
	deleteStatement, err := ast.db.Prepare(QueryDeleteRequestedStateByAppKeyAndStage)
	if err != nil {
		return err
	}
	defer func() { _ = deleteStatement.Close() }()

	_, err = deleteStatement.Exec(appKey, stage)
	if err != nil {
		return err
	}

	log.Debug().Msgf("Deleted requested state for app_key=%d, stage=%s from database", appKey, stage)
	return nil
}

func (ast *AppStateDatabase) execute(fileName string) error {
	file, err := fs.ReadFile(scriptFiles, fileName)

	if err != nil {
		return err
	}

	requests := strings.Split(string(file), ";\n")

	for _, request := range requests {
		_, err := ast.db.Exec(request)
		if err != nil {
			return err
		}
	}

	return nil
}

// stringOrEmpty is a nullable TEXT column's value, "" for NULL.
func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// nullIfEmpty stores "" as NULL.
func nullIfEmpty(value string) interface{} {
	if value == "" {
		return nil
	}
	return value
}

// imageNamesKey identifies a requested state (app_key and stage are unique
// together in practice; the row's name is part of its key only for the
// upsert).
type imageNamesKey struct {
	appKey uint64
	stage  common.Stage
}

// requestedImageNames reads the platform's image names of every requested
// state (present_image_name, new_image_name). Best effort: where they cannot
// be read (their columns are missing because the single- script failed, e.g.
// on a full disk), none is known, and the agent forms the names itself, as
// before. Read on their own so that the requested states never fail on them.
func (ast *AppStateDatabase) requestedImageNames() map[imageNamesKey][2]string {
	return ast.readImageColumns(QuerySelectRequestedStateImageNames)
}

// installedImages reads, best effort as requestedImageNames, the image each
// requested state's version was really pulled or run under, and its version.
func (ast *AppStateDatabase) installedImages() map[imageNamesKey][2]string {
	return ast.readImageColumns(QuerySelectRequestedStateInstalledImages)
}

// readImageColumns reads app_key, stage and two nullable text columns of the
// requested states; nothing where they cannot be read.
func (ast *AppStateDatabase) readImageColumns(query string) map[imageNamesKey][2]string {
	names := map[imageNamesKey][2]string{}
	rows, err := ast.db.Query(query)
	if err != nil {
		log.Debug().Err(err).Msg("could not read the stored image names; the agent forms them itself")
		return names
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var appKey uint64
		var stage common.Stage
		var first, second *string
		if err := rows.Scan(&appKey, &stage, &first, &second); err != nil {
			log.Debug().Err(err).Msg("could not read the stored image names; the agent forms them itself")
			return map[imageNamesKey][2]string{}
		}
		names[imageNamesKey{appKey, stage}] = [2]string{stringOrEmpty(first), stringOrEmpty(second)}
	}
	return names
}

// SetInstalledImage records the reference the device really pulled or ran
// version of the app under. Only the agent writes it; a sync never replaces
// it. An error means it is not recorded, and the agent finds the image by the
// other names, as before.
func (ast *AppStateDatabase) SetInstalledImage(appKey uint64, stage common.Stage, version string, ref string) error {
	_, err := ast.db.Exec(QueryUpdateRequestedStateInstalledImage, nullIfEmpty(ref), nullIfEmpty(version), appKey, stage)
	return err
}

// execer is a database or a transaction.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// writeImageNames stores the platform's image names of a requested state just
// written. Best effort, as requestedImageNames: a failure leaves the names out
// and the requested state as it was written.
func writeImageNames(db execer, payload common.TransitionPayload) {
	_, err := db.Exec(QueryUpdateRequestedStateImageNames,
		nullIfEmpty(payload.PresentImageName), nullIfEmpty(payload.NewImageName),
		payload.AppName, payload.AppKey, payload.Stage)
	if err != nil {
		log.Debug().Err(err).Str("app", payload.AppName).Msg("could not store the image names; the agent forms them itself")
	}
}
