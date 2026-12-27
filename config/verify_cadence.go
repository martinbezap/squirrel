package config

import (
	"cmp"
	"time"
)

const (
	// requiredVerifyEvery is how often a destination or machine that a volume
	// names in offload_requires is checked when no verify_every is set.
	requiredVerifyEvery = 168 * time.Hour
	// defaultVerifyWarnAfter is verify_warn_after where none is set.
	defaultVerifyWarnAfter = 720 * time.Hour
)

// VerifyCadences maps each destination and machine the agent checks to the time
// between two checks. A destination takes its own verify_every, else the [agent]
// one, else a week when a volume names it in offload_requires. A machine that a
// volume names there takes the [agent] one, else a week. Destinations with none
// of these, those `squirrel verify` can't check, and every other machine are
// left out.
func (c *Config) VerifyCadences() map[string]time.Duration {
	byDefault := map[string]time.Duration{}
	for _, v := range c.Volumes {
		for _, name := range v.OffloadRequires {
			byDefault[name] = requiredVerifyEvery
		}
	}
	agentEvery, _ := c.agentVerify()
	out := map[string]time.Duration{}
	for name, d := range c.Destinations {
		if every := cmp.Or(d.VerifyEvery, agentEvery, byDefault[name]); every > 0 && d.Verifiable() {
			out[name] = every
		}
	}
	for name := range c.Nodes {
		if byDefault[name] > 0 {
			out[name] = cmp.Or(agentEvery, requiredVerifyEvery)
		}
	}
	return out
}

// VerifyWarnAfter is how long the destination may go without a successful
// check before `status` turns amber: its own verify_warn_after,
// else the [agent] one, else 30 days.
func (c *Config) VerifyWarnAfter(destination string) time.Duration {
	var own time.Duration
	if d := c.Destinations[destination]; d != nil {
		own = d.VerifyWarnAfter
	}
	_, agentWarnAfter := c.agentVerify()
	return cmp.Or(own, agentWarnAfter, defaultVerifyWarnAfter)
}

func (c *Config) agentVerify() (every, warnAfter time.Duration) {
	if c.Agent == nil {
		return 0, 0
	}
	return c.Agent.VerifyEvery, c.Agent.VerifyWarnAfter
}
