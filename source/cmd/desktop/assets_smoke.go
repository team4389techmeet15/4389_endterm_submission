//go:build smoke || dev

package main

import (
	"embed"
	"io/fs"
)

//go:embed smokeassets/*
var smokeAssetsRaw embed.FS

func loadAssetsFS() fs.FS {
	sub, err := fs.Sub(smokeAssetsRaw, "smokeassets")
	if err != nil {
		panic("failed to load embedded smoke assets: " + err.Error())
	}
	return sub
}
