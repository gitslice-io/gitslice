package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// BindingStatus constants for projected automation_definitions.binding_status.
const (
	BindingStatusNone       = ""
	BindingStatusResolved   = "resolved"
	BindingStatusUnresolved = "unresolved"
	BindingStatusInvalid    = "invalid"
)

// AutomationDefinitionCheck represents one normalized row in
// automation_definition_checks.
type AutomationDefinitionCheck struct {
	Account      string
	AutomationID string
	Folder       string
	CheckName    string
	Required     bool
}

// AutomationDefinitionRecord represents one projected row in
// automation_definitions, hydrated with its normalized triggers, checks, and
// live schedule timing metadata.
type AutomationDefinitionRecord struct {
	Account            string
	AccountID          string
	AutomationID       string
	Name               string
	Folder             string
	ConfigFile         string
	SourceOrigin       string
	DisplayName        string
	Description        string
	TargetSliceID      string
	TargetSliceHandle  string
	TargetSliceVersion int64
	BindingStatus      string
	ActionKind         string
	RunsOn             []string
	FilterJSON         string
	Paths              []string
	Refs               []string
	Concurrency        string
	TimeoutMs          int64
	Retry              int
	HasInputs          bool
	HasManual          bool
	HasSchedule        bool
	IsCheckProducer    bool
	IsRequired         bool
	CronExpr           string
	Timezone           string
	Enabled            bool
	SourceRef          string
	DefinitionCommit   string
	ConfigHash         string
	UpdatedAt          time.Time

	// Populated on read from child tables and automation_schedules:
	Triggers    []string
	Checks      []AutomationDefinitionCheck
	NextFireAt  time.Time
	LastFiredAt time.Time
}

// AutomationDefinitionProblem represents one deterministic parse, validation,
// or duplicate-ID problem stored in automation_definition_problems.
type AutomationDefinitionProblem struct {
	Account          string
	ProblemKey       string
	Folder           string
	ConfigFile       string
	Name             string
	Message          string
	DefinitionCommit string
	UpdatedAt        time.Time
}

// AutomationProblemKey derives a deterministic hex primary-key hash for one
// folder automation problem.
func AutomationProblemKey(folder, configFile, name, message string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s",
		strings.TrimSpace(folder),
		strings.TrimSpace(configFile),
		strings.TrimSpace(name),
		strings.TrimSpace(message),
	)))
	return hex.EncodeToString(sum[:24])
}

// FolderAutomationProjection is the complete atomic projection state for one
// (account, folder), applied in a single transaction by
// ReplaceFolderAutomationProjection.
type FolderAutomationProjection struct {
	Account     string
	Folder      string
	Definitions []AutomationDefinitionRecord
	Problems    []AutomationDefinitionProblem
	Schedules   []AutomationSchedule
	Webhooks    []InboundWebhook
}

// AutomationDefinitionFilter selects projected catalog definitions for an account.
type AutomationDefinitionFilter struct {
	Account           string
	Folder            string
	FolderPrefix      string
	TargetSliceID     string
	TargetSliceIDs    []string
	TargetSliceHandle string
	Trigger           string
	HasSchedule       *bool
	HasManual         *bool
	IsCheck           *bool
	Query             string
	IncludeDisabled   bool
	AfterAutomationID string
	Limit             int
}

// AutomationRunSummary is a lightweight summary of a top-level automation run
// (parent_run_id = ”) fetched without hydrating offloaded spec/data blobs.
type AutomationRunSummary struct {
	ID              string
	Account         string
	AutomationID    string
	Folder          string
	Action          string
	EventKind       string
	Status          string
	ChangesetID     string
	CommitID        string
	TriggeredBy     string
	TriggeredByKind string
	Error           string
	CreatedAt       time.Time
	StartedAt       time.Time
	FinishedAt      time.Time
	IsPreview       bool
}
