package install

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/daropotter/index-watcher/internal/config"
)

// runtimeDir is the directory systemd creates for RuntimeDirectory=.
const runtimeDir = "/run/index-watcher"

// IndexerUnitFile renders index-watcher-indexer.service.
func IndexerUnitFile(binPath, configPath string, cfg *config.Config) string {
	return unitFile("indexer", "index", binPath, configPath, cfg,
		"CAP_DAC_READ_SEARCH CAP_DAC_OVERRIDE CAP_FOWNER")
}

// WatcherUnitFile renders index-watcher-watcher.service.
func WatcherUnitFile(binPath, configPath string, cfg *config.Config) string {
	return unitFile("watcher", "watch", binPath, configPath, cfg,
		"CAP_SYS_ADMIN CAP_DAC_READ_SEARCH CAP_DAC_OVERRIDE")
}

func unitFile(role, subcommand, binPath, configPath string, cfg *config.Config, caps string) string {
	exec := systemdQuote(binPath) + " " + subcommand
	if configPath != "" && configPath != config.DefaultPath {
		exec += " --config " + systemdQuote(configPath)
	}
	if cfg == nil {
		cfg = config.Default()
	}
	rw := []string{systemdQuote(cfg.DataDir), systemdQuote(filepath.Dir(configPath))}
	if sockDir := filepath.Dir(cfg.Socket); !config.IsUnder(sockDir, runtimeDir) {
		// '-': do not fail when the directory does not exist yet.
		rw = append(rw, "-"+systemdQuote(sockDir))
	}
	var b strings.Builder
	fmt.Fprintf(&b, `[Unit]
Description=index-watcher %s
After=local-fs.target

[Service]
Type=notify
ExecStart=%s
ExecReload=/bin/kill -HUP $MAINPID
RuntimeDirectory=index-watcher
RuntimeDirectoryMode=0755
RuntimeDirectoryPreserve=yes
Restart=on-failure
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%s
CapabilityBoundingSet=%s

[Install]
WantedBy=multi-user.target
`, role, exec, strings.Join(rw, " "), caps)
	return b.String()
}

// systemdQuote quotes a path for a unit file when it contains characters
// that systemd would split on or interpret.
func systemdQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'\\$%;") {
		return s
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `$$`, `%`, `%%`)
	return `"` + r.Replace(s) + `"`
}
