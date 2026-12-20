package tools

import "github.com/google/uuid"

// RunScope is what a named agent's run adds to its tool calls beyond the
// person it is about (ExecContext.SubjectUserID).
type RunScope struct {
	// RunTaskID is the task the run is working, if any. Caller() carries
	// it so a tool can tell which task's batch it is acting in.
	RunTaskID *uuid.UUID
}
