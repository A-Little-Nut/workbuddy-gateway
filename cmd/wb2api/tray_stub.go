//go:build !windows || !wingui

package main

func runApp(configPath string, _ bool) error {
	return serve(configPath)
}
