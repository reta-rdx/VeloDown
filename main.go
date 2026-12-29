package main

import (
	"embed"
	"log"
	"os"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	app := NewApp(os.Args)

	err := wails.Run(&options.App{
		Title:            "VeloDown",
		Width:            1200,
		Height:           780,
		MinWidth:         960,
		MinHeight:        620,
		BackgroundColour: &options.RGBA{R: 11, G: 15, B: 25, A: 255},
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		OnStartup:     app.startup,
		OnBeforeClose: app.beforeClose,
		OnShutdown:    app.shutdown,
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId: "com.velodown.desktop.singleton.v1",
			OnSecondInstanceLaunch: func(data options.SecondInstanceData) {
				app.onSecondInstance(optionsSecondInstance{
					Args:             data.Args,
					WorkingDirectory: data.WorkingDirectory,
				})
			},
		},
		Windows: &windows.Options{
			WebviewIsTransparent: false,
			WindowIsTranslucent:  false,
			Theme:                windows.SystemDefault,
		},
		Bind: []interface{}{
			app,
		},
	})
	if err != nil {
		log.Fatal(err)
	}
}
