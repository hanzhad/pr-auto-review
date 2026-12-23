package upgrade

import "errors"

type UpgradeError struct {
	Code, Message string
	Retryable     bool
	Err           error
}

func (e *UpgradeError) Error() string { return e.Code + ": " + e.Message }
func (e *UpgradeError) Unwrap() error { return e.Err }

var (
	ErrNetwork               = &UpgradeError{"network_error", "network request failed", true, nil}
	ErrRateLimited           = &UpgradeError{"rate_limited", "GitHub API rate limit exceeded", true, nil}
	ErrReleaseNotFound       = &UpgradeError{"release_not_found", "release not found", false, nil}
	ErrAssetNotFound         = &UpgradeError{"asset_not_found", "release binary asset not found", false, nil}
	ErrChecksumAssetNotFound = &UpgradeError{"checksum_asset_not_found", "SHA256SUMS asset not found", false, nil}
	ErrInvalidVersion        = &UpgradeError{"invalid_version", "invalid version format", false, nil}
	ErrUnsupportedPlatform   = &UpgradeError{"unsupported_platform", "unsupported OS or architecture", false, nil}
	ErrPartialDownload       = &UpgradeError{"partial_download", "incomplete binary download", true, nil}
	ErrChecksumMismatch      = &UpgradeError{"checksum_mismatch", "SHA-256 checksum mismatch", false, nil}
	ErrPermissionDenied      = &UpgradeError{"permission_denied", "permission denied", false, nil}
	ErrCrossDeviceRename     = &UpgradeError{"cross_device_rename", "cross-device rename failed", false, nil}
	ErrUpgradeLocked         = &UpgradeError{"upgrade_locked", "another upgrade is running", false, nil}
	ErrLockUnavailable       = &UpgradeError{"lock_unavailable", "file locking is not supported", false, nil}
	ErrDockerUnavailable     = &UpgradeError{"docker_unavailable", "docker CLI is unavailable", false, nil}
	ErrContainerNotFound     = &UpgradeError{"container_not_found", "container not found", false, nil}
	ErrPerimeterViolation    = &UpgradeError{"perimeter_violation", "container security perimeter violated", false, nil}
	ErrImagePullFailed       = &UpgradeError{"image_pull_failed", "image pull failed", true, nil}
	ErrDrainTimeout          = &UpgradeError{"drain_timeout", "container drain timed out", true, nil}
	ErrCutoverFailed         = &UpgradeError{"cutover_failed", "container cutover failed", false, nil}
	ErrProbeFailed           = &UpgradeError{"probe_failed", "container readiness probe failed", false, nil}
	ErrRollbackFailed        = &UpgradeError{"rollback_failed", "container rollback failed", false, nil}
)

func wrapErr(s *UpgradeError, msg string, cause error) error {
	return &UpgradeError{s.Code, msg, s.Retryable, errors.Join(s, cause)}
}
