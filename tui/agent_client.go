package tui

import (
	"context"
	"fmt"
	"net/http"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sync"
)

// agentStatus is what the window knows of this machine's agent.
type agentStatus struct {
	// inConfig reports an [agent] block.
	inConfig bool
	// url is where the agent is asked, empty for one without `listen`.
	url string
	// err is why it did not answer, nil for a running agent.
	err error
}

// askAgent asks the agent of cfg for its health.
func askAgent(ctx context.Context, cfg *config.Config) agentStatus {
	if cfg == nil || cfg.Agent == nil {
		return agentStatus{}
	}
	if cfg.Agent.Listen == "" {
		return agentStatus{inConfig: true}
	}
	scheme := "http"
	if cfg.Agent.TLSCert != "" {
		scheme = "https"
	}
	st := agentStatus{inConfig: true, url: fmt.Sprintf("%s://%s", scheme, cfg.Agent.Listen)}
	st.err = health(ctx, st.url, cfg.Agent.TLSCert)
	return st
}

// health probes /v1/health at url. With a certificate file it accepts an agent
// that shows exactly that certificate.
func health(ctx context.Context, url, certFile string) error {
	client := &http.Client{}
	if certFile != "" {
		fingerprint, err := agent.FingerprintCertFile(certFile)
		if err != nil {
			return err
		}
		transport := sync.PinnedTransport(fingerprint)
		defer transport.CloseIdleConnections()
		client.Transport = transport
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/v1/health", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("agent health: %s", resp.Status)
	}
	return nil
}
