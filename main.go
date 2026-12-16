package main

import (
	"embed"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"

	"redis-client/internal/updater"
)

//go:embed all:frontend/dist
var assets embed.FS

// Version is set at build time via -ldflags "-X main.Version=<tag>"; "dev" for
// local builds.
var Version = "dev"

func main() {
	// Started by the updater as the installer for a new version? Then do the
	// replacement and exit without opening a window.
	if updater.RunInstallerIfRequested(Version) {
		return
	}
	app := NewApp()
	app.version = Version

	err := wails.Run(&options.App{
		Title:     "Redis Client",
		Width:     1360,
		Height:    860,
		MinWidth:  960,
		MinHeight: 600,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 24, G: 26, B: 31, A: 1},
		OnStartup:        app.startup,
		OnShutdown:       app.shutdown,
		Linux:            linuxOptions(),
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}
