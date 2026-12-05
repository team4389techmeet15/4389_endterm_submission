//go:build !dev

package main

func launchConfig() (initialURL string, devMode bool, devPort int) {
	return "accesslayer://app/index.html", false, 0
}
