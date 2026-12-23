package hostproxy

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// DefaultContainerName is the default Docker container name for proxy routing.
	DefaultContainerName = "auto-review"
	// ContainerEnvVar configures the target Docker container name when --container is omitted.
	ContainerEnvVar = "AUTO_REVIEW_CONTAINER"
	// LocalEnvVar forces direct host execution when set to "1" or "true".
	LocalEnvVar = "AUTO_REVIEW_LOCAL"
)

var containerNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// HostFlags holds parsed host-side routing flags stripped from CLI arguments.
type HostFlags struct {
	Container         string
	ContainerExplicit bool
	Local             bool
	LocalExplicit     bool
}

// ValidateContainerName verifies that name is a safe Docker container identifier.
func ValidateContainerName(name string) error {
	if name == "" {
		return errors.New("container name must not be empty")
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("invalid container name %q: must not start with '-'", name)
	}
	if !containerNamePattern.MatchString(name) {
		return fmt.Errorf("invalid container name %q: must match %s", name, containerNamePattern.String())
	}
	return nil
}

// ParseHostFlags parses and strips --container and --local flags occurring before "--".
// All tokens from "--" onward are preserved unchanged so subcommand flags can escape
// host flag parsing.
//
// Container precedence: --container > AUTO_REVIEW_CONTAINER > DefaultContainerName.
// Mode precedence: explicit --local > explicit --container > AUTO_REVIEW_LOCAL > proxy.
func ParseHostFlags(args []string, getenv func(string) string) (HostFlags, []string, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	var flags HostFlags
	rest := make([]string, 0, len(args))

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		switch {
		case arg == "--container":
			if i+1 >= len(args) {
				return HostFlags{}, nil, errors.New("missing value for --container")
			}
			i++
			flags.Container = args[i]
			flags.ContainerExplicit = true
		case strings.HasPrefix(arg, "--container="):
			flags.Container = strings.TrimPrefix(arg, "--container=")
			flags.ContainerExplicit = true
		case arg == "--local":
			flags.Local = true
			flags.LocalExplicit = true
		case strings.HasPrefix(arg, "--local="):
			val := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "--local=")))
			switch val {
			case "true", "1":
				flags.Local = true
				flags.LocalExplicit = true
			case "false", "0":
				flags.Local = false
				flags.LocalExplicit = true
			default:
				return HostFlags{}, nil, fmt.Errorf("invalid value %q for --local", strings.TrimPrefix(arg, "--local="))
			}
		default:
			rest = append(rest, arg)
		}
	}

	if flags.ContainerExplicit {
		if err := ValidateContainerName(flags.Container); err != nil {
			return HostFlags{}, nil, err
		}
		if flags.LocalExplicit && flags.Local {
			return HostFlags{}, nil, errors.New("--local and --container are mutually exclusive")
		}
	} else {
		envName := getenv(ContainerEnvVar)
		if envName != "" {
			if err := ValidateContainerName(envName); err != nil {
				return HostFlags{}, nil, fmt.Errorf("invalid %s: %w", ContainerEnvVar, err)
			}
			flags.Container = envName
		} else {
			flags.Container = DefaultContainerName
		}
	}

	if !flags.LocalExplicit && !flags.ContainerExplicit {
		envLocal := strings.ToLower(strings.TrimSpace(getenv(LocalEnvVar)))
		switch envLocal {
		case "", "0", "false":
			flags.Local = false
		case "1", "true":
			flags.Local = true
		default:
			return HostFlags{}, nil, fmt.Errorf("invalid %s value %q: expected 1, true, 0, or false", LocalEnvVar, getenv(LocalEnvVar))
		}
	}

	return flags, rest, nil
}
