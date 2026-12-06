package jupiter

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	APIKeyEnv      = "TRADINGBOT_JUPITER_API_KEY"
	EnvironmentEnv = "TRADINGBOT_ENV"
)

// DevelopmentMode checks the process setting before a local .env.
func DevelopmentMode(getenv func(string) string) (bool, error) {
	mode, err := ReadLocalSetting(getenv, EnvironmentEnv)
	if err != nil {
		return false, err
	}
	switch mode {
	case "dev":
		return true, nil
	case "", "prod":
		return false, nil
	default:
		return false, errors.New("TRADINGBOT_ENV must be dev or prod")
	}
}

// ReadAPIKey uses the process setting first and otherwise reads just this key
// from the local .env. It never exports file entries.
func ReadAPIKey(getenv func(string) string) (string, error) {
	return ReadLocalSetting(getenv, APIKeyEnv)
}

// ReadLocalSetting reads one named setting from the environment or local .env.
// Other entries are ignored and the file does not mutate the process environment.
func ReadLocalSetting(getenv func(string) string, setting string) (string, error) {
	if value := strings.TrimSpace(getenv(setting)); value != "" {
		return value, nil
	}

	file, err := os.Open(localEnvPath())
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", errors.New("could not open local Jupiter .env")
	}
	defer file.Close()

	const maxEnvSize = 64 << 10
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("local Jupiter .env must be a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxEnvSize+1))
	if err != nil || len(raw) > maxEnvSize {
		return "", errors.New("could not read local Jupiter .env")
	}

	var result string
	found := false
	for _, line := range strings.Split(strings.TrimPrefix(string(raw), "\ufeff"), "\n") {
		name, value, assigned := strings.Cut(line, "=")
		if !assigned || strings.TrimSpace(name) != setting {
			continue
		}
		if found {
			return "", errors.New("duplicate setting in local Jupiter .env")
		}
		found = true
		result = strings.TrimSpace(value)
		if len(result) >= 2 && (result[0] == '"' || result[0] == '\'') && result[0] == result[len(result)-1] {
			result = result[1 : len(result)-1]
		}
		if strings.ContainsAny(result, " \t\r\n\"'") {
			return "", errors.New("invalid setting in local Jupiter .env")
		}
	}
	return result, nil
}

func localEnvPath() string {
	cwd, err := os.Getwd()
	if err == nil && filepath.Base(cwd) == "venue-quotes" && filepath.Base(filepath.Dir(cwd)) == "services" {
		root := filepath.Dir(filepath.Dir(cwd))
		if info, err := os.Stat(filepath.Join(root, "AGENTS.md")); err == nil && info.Mode().IsRegular() {
			return filepath.Join(root, ".env")
		}
	}
	return ".env"
}
