//go:build !ios

package main

import "errors"

// noTor stands in for Arti where the core is built for tests, off the phone.
type noTor struct{}

func newTorEngine() torEngine { return noTor{} }

func (noTor) start(string, string) error          { return errors.New("tor runs only on the phone") }
func (noTor) status() (serviceState, uint16, int) { return stateOff, 0, 0 }
func (noTor) stop()                               {}
