//go:build !windows

package config

import (
	"os"
	"strings"
)

func lookupEnv(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}
