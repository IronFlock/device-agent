package persistence

import (
	"reagent/common"
	"reagent/messenger"
	"reagent/system"
)

type Database interface {
	Init() error // responsible for creating tables etc.
	// Unsynced: no list of apps from the backend was ever stored in this
	// database, so an app it does not know may still belong on the device.
	Unsynced() bool
	// MarkSynced ends Unsynced, for the next starts too. After an error the
	// database stays unsynced.
	MarkSynced() error
	UpsertAppState(app *common.App, newState common.AppState) (common.Timestamp, error)
	UpdateDeviceStatus(messenger.DeviceStatus) error
	UpdateNetworkInterface(system.NetworkInterface) error
	UpsertRequestedStateChange(payload common.TransitionPayload) error
	// UpsertUpdatedRequestedState is UpsertRequestedStateChange that keeps the
	// port rules already stored.
	UpsertUpdatedRequestedState(payload common.TransitionPayload) error
	BulkUpsertRequestedStateChanges(payloads []common.TransitionPayload) error
	GetAppLogHistory(appName string, appKey uint64, stage common.Stage) ([]string, error)
	UpsertLogHistory(appName string, appKey uint64, stage common.Stage, logs []string) error
	ClearAllLogHistory(appName string, appKey uint64, stage common.Stage) error
	GetAppState(appKey uint64, stage common.Stage) (*common.App, error)
	GetAppStates() ([]*common.App, error)
	// GetRequestedState returns errdefs.ErrNotFound when there is no such row.
	GetRequestedState(aKey uint64, aStage common.Stage) (common.TransitionPayload, error)
	GetRequestedStates() ([]common.TransitionPayload, error)
	DeleteAppState(appKey uint64, stage common.Stage) error
	DeleteRequestedState(appKey uint64, stage common.Stage) error
	QueueTask(task func())
	Close() error
}
