package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
)

func readCredential(getenv func(string) string, name string) (string, error) {
	value, path := getenv(name), getenv(name+"_FILE")
	if path == "" {
		return value, nil
	}
	if value != "" {
		return "", fmt.Errorf("configure one source for %s", name)
	}
	return readCredentialFile(path, name)
}

func readCredentialFile(path, name string) (string, error) {
	source, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("could not read %s file", name)
	}
	defer source.Close()
	const maxSize = 4096
	raw, err := io.ReadAll(io.LimitReader(source, maxSize+1))
	value := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if err != nil || len(raw) > maxSize || value == "" || strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("invalid %s file", name)
	}
	return value, nil
}

func databaseURL(dsn, passwordFile string) (string, error) {
	if passwordFile == "" {
		return dsn, nil
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgresql" && parsed.Scheme != "postgres") ||
		parsed.Host == "" || parsed.User == nil || parsed.User.Username() == "" {
		return "", errors.New("TRADINGBOT_DATABASE_PASSWORD_FILE requires a passwordless PostgreSQL URL with a user")
	}
	_, embedded := parsed.User.Password()
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil || embedded || query.Has("password") {
		return "", errors.New("TRADINGBOT_DATABASE_PASSWORD_FILE requires a passwordless PostgreSQL URL")
	}
	password, err := readCredentialFile(passwordFile, "TRADINGBOT_DATABASE_PASSWORD")
	if err != nil {
		return "", err
	}
	parsed.User = url.UserPassword(parsed.User.Username(), password)
	return parsed.String(), nil
}
