package main

import (
	"os"
	"strings"
)

type Config struct {
	Addr        string
	MetricsAddr string
	Origins     []string
	MCPSecret   string
	HookSecret  string
	HookOrg     string
}

func loadConfig() Config {
	return Config{
		Addr:        env("TODOAPP_ADDR", ":8080"),
		MetricsAddr: env("TODOAPP_METRICS_ADDR", ":9090"),
		Origins:     parseCSV(env("TODOAPP_ORIGINS", "https://todo.example")),
		MCPSecret:   os.Getenv("TODOAPP_MCP_SECRET"),
		HookSecret:  os.Getenv("TODOAPP_HOOK_SECRET"),
		HookOrg:     env("TODOAPP_HOOK_ORG", "acme"),
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func parseCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}
