package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The native confirmation dialogs honor ConfirmRequest.Sensitive on every shell (VHA-021):
// the Go side passes the flag and wipes its C strings, macOS keeps the dialog out of screen
// capture and drops the secret when it closes, and Linux wipes its copies. The test reads
// the sources, so it runs on any host, including where the other shell cannot build.
func TestSensitiveDialogsAreForwardedAndWiped(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	confirmFunc := regexp.MustCompile(`(?s)func \(s \*\w+Shell\) confirm\(.*?\n}\n`)
	for _, goFile := range []string{"shell_darwin.go", "shell_linux.go"} {
		body := confirmFunc.FindString(read(goFile))
		if body == "" {
			t.Fatalf("%s: confirm not found", goFile)
		}
		for _, want := range []string{"req.Sensitive", "C.al_free_cstring_wiped(", "destructive, sensitive)"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: confirm lacks %q", goFile, want)
			}
		}
		if strings.Contains(body, "C.free(") {
			t.Errorf("%s: confirm frees a C string without wiping it", goFile)
		}
	}
	for _, header := range []string{"shell_darwin.h", "shell_linux.h"} {
		src := read(header)
		if !regexp.MustCompile(`(?s)void al_confirm_dialog\([^)]*int destructive,\s*int sensitive\s*\);`).MatchString(src) {
			t.Errorf("%s: al_confirm_dialog does not take sensitive", header)
		}
		if !strings.Contains(src, "void al_free_cstring_wiped(char *p);") {
			t.Errorf("%s: al_free_cstring_wiped missing", header)
		}
	}

	mac := read("shell_darwin.m")
	for _, want := range []string{
		"alert.window.sharingType = NSWindowSharingNone;",
		`alert.informativeText = @"";`,
		"memset_s(p, n, 0, n);",
	} {
		if !strings.Contains(mac, want) {
			t.Errorf("shell_darwin.m lacks %q", want)
		}
	}
	linux := read("shell_linux.c")
	for _, want := range []string{
		"j->sensitive = sensitive != 0;",
		`g_object_set(dialog, "secondary-text", "", NULL);`,
		"al_wipe_free(j->detail);",
		"explicit_bzero(p, strlen(p));",
	} {
		if !strings.Contains(linux, want) {
			t.Errorf("shell_linux.c lacks %q", want)
		}
	}
}
