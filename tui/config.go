package tui

import (
	"bytes"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
)

// readConfig loads the config file again where its bytes differ from the ones
// of the configuration in use. A file that does not load leaves that one in use.
func (m *dashboardModel) readConfig() {
	if m.configPath == "" {
		return
	}
	digest, err := config.FileDigest(m.configPath)
	if err == nil && m.cfg != nil && bytes.Equal(digest, m.cfg.Digest) {
		m.configErr = nil
		return
	}
	var next *config.Config
	if err == nil {
		next, err = config.Load(m.configPath)
	}
	if config.IsMissing(err) && m.cfg == nil {
		err = nil
	}
	m.configErr = err
	if next != nil {
		m.cfg = next
		m.countedAt, m.recount = time.Time{}, true
	}
}

// renderConfigError is the line about a config file that does not load.
func (m *dashboardModel) renderConfigError() string {
	if m.configErr == nil {
		return ""
	}
	reason := strings.Join(strings.Fields(m.configErr.Error()), " ")
	if m.cfg == nil {
		return styleWarn.Render("the config file does not load: " + reason)
	}
	return styleWarn.Render("showing the last config that loaded: " + reason)
}
