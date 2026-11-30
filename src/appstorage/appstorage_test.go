package appstorage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reagent/common"
	"reagent/container"
	"testing"
)

type fakeDocker struct {
	volumes    []container.DiskUsageVolume
	containers []container.DiskUsageContainer
	err        error
}

func (f *fakeDocker) DiskUsage(context.Context) ([]container.DiskUsageVolume, []container.DiskUsageContainer, error) {
	return f.volumes, f.containers, f.err
}

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testConfig lays out an agent folder like a device's: apps/prod/<name> for
// /data folders, apps/compose/<name> for compose folders, apps/shared.
func testConfig(t *testing.T, apps ...App) Config {
	t.Helper()
	root := t.TempDir()
	// t.TempDir lives below /tmp on Linux, which counts as a system folder.
	saved := systemPrefixes
	systemPrefixes = []string{"/dev", "/sys", "/proc"}
	t.Cleanup(func() { systemPrefixes = saved })
	return Config{
		AppsDirectory:  filepath.Join(root, "apps"),
		AppsComposeDir: filepath.Join(root, "apps", "compose"),
		AppsSharedDir:  filepath.Join(root, "apps", "shared"),
		AgentDir:       filepath.Join(root, "agent"),
		Apps:           func() ([]App, error) { return apps, nil },
	}
}

func usageOf(t *testing.T, r *Report, appKey uint64) Usage {
	t.Helper()
	for _, u := range r.Apps {
		if u.AppKey == appKey {
			return u
		}
	}
	t.Fatalf("no usage for app %d in %+v", appKey, r.Apps)
	return Usage{}
}

func TestMeasureComposeApp(t *testing.T) {
	cfg := testConfig(t, App{AppKey: 6, AppName: "Flow_Meter"})
	project := common.NormalizeComposeProjectName(common.BuildComposeContainerName(common.PROD, 6, "Flow_Meter"))
	composeDir := filepath.Join(cfg.AppsComposeDir, "Flow_Meter")
	writeFile(t, filepath.Join(composeDir, "docker-compose.yml"), 100)
	writeFile(t, filepath.Join(composeDir, "data", "readings.db"), 4000) // ./data:/data
	hostDir := filepath.Join(filepath.Dir(cfg.AppsDirectory), "mnt-usb")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}

	docker := &fakeDocker{
		volumes: []container.DiskUsageVolume{
			{Name: project + "_db", Labels: map[string]string{composeProjectLabel: project}, Size: 5000},
			// Kept by compose down: labeled, mounted by no container.
			{Name: project + "_cache", Labels: map[string]string{composeProjectLabel: project}, Size: 700},
		},
		containers: []container.DiskUsageContainer{
			{
				Names:  []string{"/" + project + "-db-1"},
				Labels: map[string]string{composeProjectLabel: project},
				SizeRw: 300,
				Mounts: []container.DiskUsageMount{
					{Type: "volume", Name: project + "_db"},
					{Type: "bind", Source: filepath.Join(composeDir, "data")},
					{Type: "bind", Source: hostDir},
					{Type: "bind", Source: cfg.AppsSharedDir},
					{Type: "bind", Source: "/dev/ttyUSB0"},
				},
			},
			{Names: []string{"/" + project + "-web-1"}, Labels: map[string]string{composeProjectLabel: project}, SizeRw: 20},
		},
	}

	r, err := Measure(context.Background(), docker, cfg)
	if err != nil {
		t.Fatal(err)
	}
	u := usageOf(t, r, 6)
	if u.VolumesBytes != 5700 || len(u.Volumes) != 2 || u.Volumes[0].Name != project+"_db" {
		t.Errorf("volumes: got %d %+v, want 5700 with %s_db first", u.VolumesBytes, u.Volumes, project)
	}
	if u.FolderBytes != 4100 {
		t.Errorf("folder bytes: got %d, want 4100", u.FolderBytes)
	}
	if u.ContainerBytes != 320 {
		t.Errorf("container bytes: got %d, want 320", u.ContainerBytes)
	}
	if len(u.HostPaths) != 1 || u.HostPaths[0] != hostDir {
		t.Errorf("host paths: got %v, want only %s", u.HostPaths, hostDir)
	}
}

func TestMeasureSingleContainerApp(t *testing.T) {
	cfg := testConfig(t, App{AppKey: 7, AppName: "Sensor"})
	writeFile(t, filepath.Join(cfg.AppsDirectory, "prod", "sensor", "state.json"), 1234)
	writeFile(t, filepath.Join(cfg.AppsDirectory, "dev", "sensor", "dev.json"), 99999) // the development run

	docker := &fakeDocker{
		volumes: []container.DiskUsageVolume{
			{Name: "3f2a9c", Size: 800}, // anonymous volume of the image's VOLUME
			{Name: "someone-elses", Size: 1 << 30},
		},
		containers: []container.DiskUsageContainer{
			{
				Names:  []string{"/prod_7_sensor"},
				SizeRw: 50,
				Mounts: []container.DiskUsageMount{
					{Type: "bind", Source: filepath.Join(cfg.AppsDirectory, "prod", "sensor")},
					{Type: "volume", Name: "3f2a9c"},
				},
			},
			{Names: []string{"/dev_7_sensor"}, SizeRw: 77777, Mounts: []container.DiskUsageMount{{Type: "volume", Name: "someone-elses"}}},
			{Names: []string{"/portainer"}, SizeRw: 1 << 20},
		},
	}

	r, err := Measure(context.Background(), docker, cfg)
	if err != nil {
		t.Fatal(err)
	}
	u := usageOf(t, r, 7)
	if u.VolumesBytes != 800 || u.FolderBytes != 1234 || u.ContainerBytes != 50 || len(u.HostPaths) != 0 {
		t.Errorf("got %+v, want volumes 800, folder 1234, container 50, no host paths", u)
	}
}

func TestMeasureStoppedAppWithoutFolders(t *testing.T) {
	cfg := testConfig(t, App{AppKey: 8, AppName: "idle"})
	r, err := Measure(context.Background(), &fakeDocker{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if u := usageOf(t, r, 8); u.VolumesBytes != 0 || u.FolderBytes != 0 || u.ContainerBytes != 0 || len(u.Volumes) != 0 || len(u.HostPaths) != 0 {
		t.Errorf("got %+v, want an all-zero entry", u)
	}
}

func TestMeasureSkipsUnknownVolumeSize(t *testing.T) {
	cfg := testConfig(t, App{AppKey: 9, AppName: "nfs"})
	project := common.NormalizeComposeProjectName(common.BuildComposeContainerName(common.PROD, 9, "nfs"))
	docker := &fakeDocker{volumes: []container.DiskUsageVolume{
		{Name: "remote", Labels: map[string]string{composeProjectLabel: project}, Size: -1},
	}}
	r, err := Measure(context.Background(), docker, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if u := usageOf(t, r, 9); u.VolumesBytes != 0 || len(u.Volumes) != 0 {
		t.Errorf("got %+v, want the volume of unknown size left out", u)
	}
}

func TestMeasureKeepsLargestVolumes(t *testing.T) {
	cfg := testConfig(t, App{AppKey: 10, AppName: "many"})
	project := common.NormalizeComposeProjectName(common.BuildComposeContainerName(common.PROD, 10, "many"))
	docker := &fakeDocker{}
	var total int64
	for i := range maxVolumesPerApp + 5 {
		size := int64(i + 1)
		total += size
		docker.volumes = append(docker.volumes, container.DiskUsageVolume{
			Name: fmt.Sprintf("v%02d", i), Labels: map[string]string{composeProjectLabel: project}, Size: size,
		})
	}
	r, err := Measure(context.Background(), docker, cfg)
	if err != nil {
		t.Fatal(err)
	}
	u := usageOf(t, r, 10)
	if len(u.Volumes) != maxVolumesPerApp || u.Volumes[0].Bytes != int64(maxVolumesPerApp+5) || u.VolumesBytes != total {
		t.Errorf("got %d volumes, first %+v, total %d; want %d largest first and the full total %d",
			len(u.Volumes), u.Volumes[0], u.VolumesBytes, maxVolumesPerApp, total)
	}
}

func TestMeasureFailsWhenDockerFails(t *testing.T) {
	cfg := testConfig(t, App{AppKey: 6, AppName: "x"})
	if _, err := Measure(context.Background(), &fakeDocker{err: errors.New("daemon down")}, cfg); err == nil {
		t.Error("want the daemon's error, so the last measurement is kept")
	}
}

func TestStatsFields(t *testing.T) {
	saved := last.Load()
	t.Cleanup(func() { last.Store(saved) })

	last.Store(nil)
	pending, _ := StatsFields()["app_storage"].(common.Dict)
	if apps, ok := pending["apps"].([]common.Dict); !ok || len(apps) != 0 || pending["measured_at"] != nil {
		t.Errorf("before the first pass: got %v, want app_storage with no apps and no measured_at", pending)
	}

	cfg := testConfig(t, App{AppKey: 6, AppName: "x"})
	r, err := Measure(context.Background(), &fakeDocker{volumes: []container.DiskUsageVolume{}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	last.Store(r)
	stats, ok := StatsFields()["app_storage"].(common.Dict)
	if !ok {
		t.Fatalf("app_storage: got %T, want common.Dict", StatsFields()["app_storage"])
	}
	if _, ok := stats["measured_at"].(string); !ok {
		t.Errorf("measured_at: got %T, want an RFC 3339 string", stats["measured_at"])
	}
	apps, _ := stats["apps"].([]common.Dict)
	if len(apps) != 1 || apps[0]["app_key"] != uint64(6) {
		t.Errorf("apps: got %v", stats["apps"])
	}
	if _, has := apps[0]["volumes"]; has {
		t.Error("an app without volumes must not carry an empty volumes list")
	}
}
