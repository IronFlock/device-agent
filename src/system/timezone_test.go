package system

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTimeZone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the files read are those of Linux and macOS")
	}

	tests := []struct {
		name  string
		links map[string]string
		files map[string]string
		want  string
	}{
		{
			name:  "absolute link",
			links: map[string]string{"/etc/localtime": "/usr/share/zoneinfo/Europe/Berlin"},
			want:  "Europe/Berlin",
		},
		{
			name:  "relative link",
			links: map[string]string{"/etc/localtime": "../usr/share/zoneinfo/America/Argentina/Buenos_Aires"},
			want:  "America/Argentina/Buenos_Aires",
		},
		{
			name:  "macOS",
			links: map[string]string{"/etc/localtime": "/var/db/timezone/zoneinfo/Europe/Berlin"},
			want:  "Europe/Berlin",
		},
		{
			name: "through a writable place of a read-only root",
			links: map[string]string{
				"/etc/localtime":      "/data/etc/localtime",
				"/data/etc/localtime": "../../usr/share/zoneinfo/Asia/Tokyo",
			},
			want: "Asia/Tokyo",
		},
		{
			name: "an alias keeps the name the device was set to",
			links: map[string]string{
				"/etc/localtime":                      "/usr/share/zoneinfo/Europe/Busingen",
				"/usr/share/zoneinfo/Europe/Busingen": "Zurich",
			},
			want: "Europe/Busingen",
		},
		{
			name:  "the posix directory is no part of the name",
			links: map[string]string{"/etc/localtime": "/usr/share/zoneinfo/posix/Europe/Berlin"},
			want:  "Europe/Berlin",
		},
		{
			name:  "nobody set the device up",
			links: map[string]string{"/etc/localtime": "/usr/share/zoneinfo/Etc/UTC"},
			want:  "Etc/UTC",
		},
		{
			name:  "the link comes before /etc/timezone",
			links: map[string]string{"/etc/localtime": "/usr/share/zoneinfo/Europe/Berlin"},
			files: map[string]string{"/etc/timezone": "Etc/UTC\n"},
			want:  "Europe/Berlin",
		},
		{
			name:  "a copied zone file has no name",
			files: map[string]string{"/etc/localtime": "TZif2"},
			want:  "",
		},
		{
			name:  "/etc/timezone names the copied zone file",
			files: map[string]string{"/etc/localtime": "TZif2", "/etc/timezone": "Europe/Berlin\n"},
			want:  "Europe/Berlin",
		},
		{
			name:  "a link to an unknown zone leaves it to /etc/timezone",
			links: map[string]string{"/etc/localtime": "/usr/share/zoneinfo/Plant/Hall7"},
			files: map[string]string{"/etc/timezone": "Europe/Berlin"},
			want:  "Europe/Berlin",
		},
		{
			name:  "an unknown name in /etc/timezone",
			files: map[string]string{"/etc/timezone": "Plant/Hall7\n"},
			want:  "",
		},
		{
			name:  "Go's own name for the machine's zone",
			files: map[string]string{"/etc/timezone": "Local\n"},
			want:  "",
		},
		{
			name:  "an empty /etc/timezone is not UTC",
			files: map[string]string{"/etc/timezone": "\n"},
			want:  "",
		},
		{
			name:  "links in a circle",
			links: map[string]string{"/etc/localtime": "/etc/other", "/etc/other": "localtime"},
			want:  "",
		},
		{name: "nothing there", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			at := func(name string) string {
				full := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
				return full
			}
			for name, target := range tt.links {
				require.NoError(t, os.Symlink(target, at(name)))
			}
			for name, content := range tt.files {
				require.NoError(t, os.WriteFile(at(name), []byte(content), 0o600))
			}

			assert.Equal(t, tt.want, timeZoneBelow(root))
		})
	}
}

// The zone is read at every call: a changed one is seen by a running agent.
func TestTimeZoneFollowsAChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the files read are those of Linux and macOS")
	}
	root := t.TempDir()
	link := filepath.Join(root, "etc", "localtime")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))

	require.NoError(t, os.Symlink("/usr/share/zoneinfo/Etc/UTC", link))
	assert.Equal(t, "Etc/UTC", timeZoneBelow(root))

	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink("/usr/share/zoneinfo/Europe/Berlin", link))
	assert.Equal(t, "Europe/Berlin", timeZoneBelow(root))
}
