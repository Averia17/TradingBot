// Package secret_file loads mounted service credentials without placing them in process arguments or logs.
package secret_file

import (
	"errors"
	"io"
	"net/url"
	"os"
	"strings"
	"unicode"
)

func Value(getenv func(string) string, name string) (string, error) {
	value, path := getenv(name), getenv(name+"_FILE")
	if path == "" {
		return value, nil
	}
	if value != "" {
		return "", errors.New("configure only one source for " + name)
	}
	invalid := errors.New("cannot read valid " + name + " from its file")
	file, err := os.Open(path)
	if err != nil {
		return "", invalid
	}
	defer file.Close()
	info, err := file.Stat()
	const maxSize = 8192
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
		return "", invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	value = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if err != nil || len(data) > maxSize || value == "" || strings.ContainsFunc(value, unicode.IsControl) {
		return "", invalid
	}
	return value, nil
}

func DatabaseURL(getenv func(string) string, name string) (string, error) {
	dsn := getenv(name)
	password, err := Value(getenv, strings.TrimSuffix(name, "_URL")+"_PASSWORD")
	if err != nil || password == "" {
		return dsn, err
	}
	parsed, err := url.Parse(dsn)
	invalid := errors.New(name + " must be a PostgreSQL URL with a username and no password when using a separate password")
	if err != nil || parsed.User == nil || parsed.User.Username() == "" || parsed.Host == "" ||
		(parsed.Scheme != "postgresql" && parsed.Scheme != "postgres") {
		return "", invalid
	}
	_, embedded := parsed.User.Password()
	if embedded || parsed.Query().Has("password") {
		return "", invalid
	}
	parsed.User = url.UserPassword(parsed.User.Username(), password)
	return parsed.String(), nil
}
