package syncerr

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Common error codes for alerts and tidectl.
const (
	CodeGitAuth            = "git_auth"
	CodeGitFetch           = "git_fetch"
	CodeComposeApply       = "compose_apply"
	CodeComposeUp          = "compose_up"
	CodeRollbackFailed     = "rollback_failed"
	CodeSecretsSOPS        = "secrets_sops"
	CodeSecretsVault       = "secrets_vault"
	CodeSecretsUnavailable = "secrets_unavailable"
	CodeSecretsInvalidValue = "secrets_invalid_value"
	CodeSecretsPathMissing = "secrets_path_missing"
	CodeCredentials        = "credentials"
	CodeTimeout            = "timeout"
	CodeEnvFileMissing     = "env_file_missing"
	CodeEnvFileEmpty       = "env_file_empty"
	CodeEnvKeyMissing      = "env_key_missing"
	CodeBlockedByCI        = "blocked_by_ci"
	CodeDirtyWorktree      = "dirty_worktree"
	CodeUnhealthy          = "unhealthy"
	CodeBuildForbidden     = "build_forbidden"
	CodeRegistryAuth       = "registry_auth"
	CodePullFailed         = "pull_failed"
	CodeImageNotFound      = "image_not_found"
	CodeOneshotFailed      = "oneshot_failed"
	CodeOneshotTimeout     = "oneshot_timeout"
	CodeValidation         = "validation_failed"
	CodePortConflict       = "port_conflict"
	CodeVolumeMissing      = "volume_missing"
	CodeVolumeNameRejected = "volume_name_rejected"
	CodeDigestRequired     = "digest_required"
	CodeRegistryDenied     = "registry_not_allowed"
	CodeUnsetVar           = "unset_var"
	CodeDockerAPI          = "docker_api_incompatible"
	CodeRegistration       = "registration_failed"
	CodeUnknown            = "unknown"
)

// Stages of a sync pipeline.
const (
	StageCredentials = "credentials"
	StageFetch       = "fetch"
	StageSecrets     = "secrets"
	StageCompose     = "compose"
	StageCIGate      = "ci_gate"
	StageHealth      = "health"
	StageValidate    = "validate"
	StageRegistry    = "registry"
	StagePull        = "pull"
	StageUnknown     = "unknown"
)

// Error is a structured sync failure.
type Error struct {
	Code    string `json:"code"`
	Stage   string `json:"stage"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

// GetCode returns the error code (for metrics).
func (e *Error) GetCode() string {
	if e == nil || e.Code == "" {
		return CodeUnknown
	}
	return e.Code
}

// GetStage returns the error stage (for metrics).
func (e *Error) GetStage() string {
	if e == nil || e.Stage == "" {
		return StageUnknown
	}
	return e.Stage
}

// New builds a structured error.
func New(code, stage, message string) *Error {
	code = strings.TrimSpace(code)
	stage = strings.TrimSpace(stage)
	message = strings.TrimSpace(message)
	if code == "" {
		code = CodeUnknown
	}
	if stage == "" {
		stage = StageUnknown
	}
	return &Error{Code: code, Stage: stage, Message: message}
}

// Wrap annotates an error with code/stage.
func Wrap(code, stage string, err error) *Error {
	if err == nil {
		return nil
	}
	var se *Error
	if errors.As(err, &se) && se != nil {
		if code != "" {
			se.Code = code
		}
		if stage != "" {
			se.Stage = stage
		}
		return se
	}
	return New(code, stage, err.Error())
}

// Encode serializes for DB storage (JSON). Empty if nil/empty message.
func Encode(err error) string {
	if err == nil {
		return ""
	}
	var se *Error
	if !errors.As(err, &se) || se == nil {
		se = New(CodeUnknown, StageUnknown, err.Error())
	}
	data, encErr := json.Marshal(se)
	if encErr != nil {
		return se.Message
	}
	return string(data)
}

// Decode parses a stored sync error into structured fields.
// Plaintext legacy values become code=unknown.
func Decode(raw string) (code, stage, message string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", ""
	}
	if strings.HasPrefix(raw, "{") {
		var se Error
		if err := json.Unmarshal([]byte(raw), &se); err == nil && (se.Code != "" || se.Message != "") {
			if se.Code == "" {
				se.Code = CodeUnknown
			}
			if se.Stage == "" {
				se.Stage = StageUnknown
			}
			if se.Message == "" {
				se.Message = raw
			}
			return se.Code, se.Stage, se.Message
		}
	}
	return CodeUnknown, StageUnknown, raw
}

// Classify maps a free-form apply/git error into code/stage heuristics.
func Classify(err error) *Error {
	if err == nil {
		return nil
	}
	var se *Error
	if errors.As(err, &se) && se != nil {
		return se
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "context deadline exceeded") || strings.Contains(lower, "timed out"):
		return New(CodeTimeout, StageCompose, msg)
	case strings.Contains(lower, "authentication") || strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "invalid deploy key") || strings.Contains(lower, "git token"):
		return New(CodeGitAuth, StageFetch, msg)
	case strings.Contains(lower, "blocked_by_ci") || strings.Contains(lower, "deploy blocked") ||
		strings.Contains(lower, "ci_pending") || strings.Contains(lower, "ci_failed"):
		return New(CodeBlockedByCI, StageCIGate, msg)
	case strings.Contains(lower, "dirty worktree") || strings.Contains(lower, "dirty_worktree"):
		return New(CodeDirtyWorktree, StageFetch, msg)
	case strings.Contains(lower, "env_file missing") || strings.Contains(lower, "env_file_missing"):
		return New(CodeEnvFileMissing, StageCompose, msg)
	case strings.Contains(lower, "prepare repo") || strings.Contains(lower, "fetch") || strings.Contains(lower, "clone"):
		return New(CodeGitFetch, StageFetch, msg)
	case strings.Contains(lower, "sops"):
		return New(CodeSecretsSOPS, StageSecrets, msg)
	case strings.Contains(lower, "vault"):
		return New(CodeSecretsVault, StageSecrets, msg)
	case strings.Contains(lower, "credential"):
		return New(CodeCredentials, StageCredentials, msg)
	case strings.Contains(lower, "build_forbidden"):
		return New(CodeBuildForbidden, StageValidate, msg)
	case strings.Contains(lower, "registry_auth"):
		return New(CodeRegistryAuth, StageRegistry, msg)
	case strings.Contains(lower, "image_not_found"):
		return New(CodeImageNotFound, StagePull, msg)
	case strings.Contains(lower, "pull_failed"):
		return New(CodePullFailed, StagePull, msg)
	case strings.Contains(lower, "oneshot_failed"):
		return New(CodeOneshotFailed, StageCompose, msg)
	case strings.Contains(lower, "oneshot_timeout"):
		return New(CodeOneshotTimeout, StageCompose, msg)
	case strings.Contains(lower, "project_conflict") || strings.Contains(lower, "project_invalid") || strings.Contains(lower, "name_conflict") || strings.Contains(lower, "validation_failed"):
		return New(CodeValidation, StageValidate, msg)
	case strings.Contains(lower, "port_conflict"):
		return New(CodePortConflict, StageValidate, msg)
	case strings.Contains(lower, "volume_name_rejected"):
		return New(CodeVolumeNameRejected, StageValidate, msg)
	case strings.Contains(lower, "volume_missing"):
		return New(CodeVolumeMissing, StageValidate, msg)
	case strings.Contains(lower, "digest_required"):
		return New(CodeDigestRequired, StageValidate, msg)
	case strings.Contains(lower, "registry_not_allowed"):
		return New(CodeRegistryDenied, StageValidate, msg)
	case strings.Contains(lower, "policy_violation"):
		return New(CodeValidation, StageValidate, msg)
	case strings.Contains(lower, "unset_var"):
		return New(CodeUnsetVar, StageValidate, msg)
	case strings.Contains(lower, "docker_api_incompatible") ||
		(strings.Contains(lower, "client version") && strings.Contains(lower, "minimum supported api version")):
		return New(CodeDockerAPI, StageCompose, msg)
	case strings.Contains(lower, "compose") || strings.Contains(lower, "docker"):
		return New(CodeComposeApply, StageCompose, msg)
	default:
		return New(CodeUnknown, StageUnknown, msg)
	}
}

// FormatHuman returns a short display string.
func FormatHuman(code, stage, message string) string {
	message = strings.TrimSpace(message)
	if code == "" || code == CodeUnknown {
		return message
	}
	if stage == "" || stage == StageUnknown {
		return fmt.Sprintf("[%s] %s", code, message)
	}
	return fmt.Sprintf("[%s/%s] %s", code, stage, message)
}
