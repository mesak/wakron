package spec

import "time"

// RunSpec is what the scheduler hands to wakebell-exec through the run directory.
type RunSpec struct {
	RunID     string   `json:"run_id"`
	Command   []string `json:"command"`
	Workdir   string   `json:"workdir,omitempty"`
	Env       []string `json:"env"`
	Deadline  int64    `json:"deadline_unix_ms"`
	GraceMS   int64    `json:"grace_ms"`
	MaxOutput int64    `json:"max_output_bytes"`
}

// RunResult is written by wakebell-exec. It comes from inside the container, so
// the scheduler treats it as untrusted input.
type RunResult struct {
	ExitCode    int       `json:"exit_code"`
	Outcome     string    `json:"outcome"` // exited | timeout | cancelled | start_failed
	Error       string    `json:"error,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	EndedAt     time.Time `json:"ended_at"`
	StdoutBytes int64     `json:"stdout_bytes"`
	StderrBytes int64     `json:"stderr_bytes"`
	Truncated   bool      `json:"truncated"`
	Killed      int       `json:"leftover_processes_killed"`
}

type Progress struct {
	LastOutput time.Time `json:"last_output"`
	Bytes      int64     `json:"bytes"`
}

const RunEnv = "WAKEBELL_RUN_ID"
