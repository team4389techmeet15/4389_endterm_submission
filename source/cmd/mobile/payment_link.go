package main

import (
	"sync"

	"accesslayer/internal/app"
)

var earlyPaymentLinks struct {
	sync.Mutex
	links []string
}

// openPaymentLink preserves a bounded set of links until the mobile core starts.
func openPaymentLink(raw string) {
	earlyPaymentLinks.Lock()
	if len(earlyPaymentLinks.links) < 4 {
		earlyPaymentLinks.links = append(earlyPaymentLinks.links, raw)
	}
	earlyPaymentLinks.Unlock()
	if c := current(); c != nil {
		drainPaymentLinks(c)
	}
}

// drainPaymentLinks passes early links to the core in arrival order.
func drainPaymentLinks(c *core) {
	if c.api == nil {
		return
	}
	earlyPaymentLinks.Lock()
	defer earlyPaymentLinks.Unlock()
	for _, raw := range earlyPaymentLinks.links {
		if err := app.OpenPaymentLink(c.api, raw); err != nil && c.native != nil {
			c.Notify(app.Notice{Kind: "payment.link_error"})
		}
	}
	earlyPaymentLinks.links = nil
}
