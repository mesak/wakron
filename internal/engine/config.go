package engine

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"time"

	"go.yaml.in/yaml/v3"
	"wakron/internal/spec"
)

type AgentCfg struct {
	ID        string      `yaml:"id"`
	Container string      `yaml:"container"`
	User      string      `yaml:"user"`
	Workdir   string      `yaml:"workdir"`
	Command   []string    `yaml:"command"`
	Timezone  string      `yaml:"timezone"`
	Limits    spec.Limits `yaml:"limits"`
}

type Config struct {
	Version       int        `yaml:"version"`
	MaxConcurrent int        `yaml:"max_concurrent"`
	Agents        []AgentCfg `yaml:"-"`
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Config `yaml:",inline"`
		Agents []yaml.Node `yaml:"agents"`
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(&raw); err != nil {
		return nil, err
	}
	c := raw.Config
	if c.Version != 2 {
		return nil, fmt.Errorf("version must be 2")
	}
	if c.MaxConcurrent == 0 {
		c.MaxConcurrent = 8
	} else if c.MaxConcurrent < 0 {
		return nil, fmt.Errorf("max_concurrent must be positive")
	}
	seen := map[string]bool{}
	for i := range raw.Agents {
		a := AgentCfg{Timezone: "Asia/Taipei", Limits: spec.DefaultLimits()} // fields left out keep the default
		nb, _ := yaml.Marshal(&raw.Agents[i])
		nd := yaml.NewDecoder(bytes.NewReader(nb))
		nd.KnownFields(true)
		if err := nd.Decode(&a); err != nil {
			return nil, fmt.Errorf("agent %d: %w", i+1, err)
		}
		if err := fillLanes(nb, a.Limits.Lanes); err != nil {
			return nil, fmt.Errorf("agent %d: %w", i+1, err)
		}
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`).MatchString(a.ID) || seen[a.ID] {
			return nil, fmt.Errorf("agent %d: id is invalid or repeated", i+1)
		}
		seen[a.ID] = true
		if _, err := time.LoadLocation(a.Timezone); err != nil || a.Timezone == "" || a.Timezone == "Local" {
			return nil, fmt.Errorf("agent %s: timezone must be an IANA name such as Asia/Taipei", a.ID)
		}
		l := a.Limits
		if a.Container == "" || len(a.Command) == 0 {
			return nil, fmt.Errorf("agent %s: container and command are required", a.ID)
		}
		if l.MaxRunsPerDay < 1 || l.MaxFailuresPerDay < 1 || l.MaxConsecutiveFailures < 1 || l.MaxSchedules < 1 || l.MaxOutputBytes < 1 || l.Lanes["default"].Slots < 1 {
			return nil, fmt.Errorf("agent %s: limits must be positive and define a default lane", a.ID)
		}
		if l.MinInterval.D() < time.Second {
			return nil, fmt.Errorf("agent %s: min_interval must be at least 1s", a.ID)
		}
		a.Limits.Timezone = a.Timezone
		c.Agents = append(c.Agents, a)
	}
	return &c, nil
}

// fillLanes gives a lane that sets only some fields the defaults for the rest;
// the YAML decoder replaces map entries as a whole.
func fillLanes(agent []byte, lanes map[string]spec.Lane) error {
	var raw struct {
		Limits struct {
			Lanes map[string]struct {
				Slots      *int      `yaml:"slots"`
				MaxTimeout *spec.Dur `yaml:"max_timeout"`
			} `yaml:"lanes"`
		} `yaml:"limits"`
	}
	if err := yaml.Unmarshal(agent, &raw); err != nil {
		return err
	}
	def := spec.DefaultLimits().Lanes
	for name, set := range raw.Limits.Lanes {
		l := def[name]
		if set.Slots != nil {
			l.Slots = *set.Slots
		}
		if set.MaxTimeout != nil {
			l.MaxTimeout = *set.MaxTimeout
		}
		if l.Slots < 1 || l.MaxTimeout <= 0 {
			return fmt.Errorf("lane %s needs slots and max_timeout, both positive", name)
		}
		lanes[name] = l
	}
	return nil
}
