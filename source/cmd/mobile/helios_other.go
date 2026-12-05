//go:build !ios

package main

import "errors"

// noHelios stands in for Helios where the core is built for tests, off the phone.
type noHelios struct{}

func newHeliosEngine() heliosEngine { return noHelios{} }

func (noHelios) start(string, string, string, string) error {
	return errors.New("helios runs only on the phone")
}
func (noHelios) status() (serviceState, uint16) { return stateOff, 0 }
func (noHelios) stop()                          {}
