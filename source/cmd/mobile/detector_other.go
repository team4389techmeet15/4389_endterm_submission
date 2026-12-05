//go:build !ios

package main

import "errors"

// noDetector stands in for the detector where the core is built for tests, off the phone.
type noDetector struct{}

func newDetectorEngine() detectorEngine { return noDetector{} }

func (noDetector) start(string, string) error {
	return errors.New("the detector runs only on the phone")
}
func (noDetector) status() (serviceState, uint16) { return stateOff, 0 }
func (noDetector) stop()                          {}
