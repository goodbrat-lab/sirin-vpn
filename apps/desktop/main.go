package main

import (
	"embed"
	"log"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed build/windows/icon.ico
var trayIcon []byte

func main() {
	appService := NewApp()

	// Регистрируем URI-схему sirin:// в HKCU (best-effort)
	_ = RegisterURIScheme()

	// Если запущены по deep-link (sirin://key?uuid=...), сразу импортируем ключ
	for _, arg := range os.Args[1:] {
		if uuid := ParseSirinDeepLink(arg); uuid != "" {
			if err := appService.SaveKey(uuid); err == nil {
				log.Printf("[deeplink] Ключ успешно импортирован из ссылки")
			}
			break
		}
	}

	var quitting atomic.Bool

	app := application.New(application.Options{
		Name:        "Сирин",
		Description: "Клиент Sirin VPN",
		Services: []application.Service{
			application.NewService(appService),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
		Windows: application.WindowsOptions{
			DisableQuitOnLastWindowClosed: true,
		},
	})

	win := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "Сирин",
		Width:            400,
		Height:           620,
		BackgroundColour: application.NewRGB(10, 14, 23),
		URL:              "/",
	})

	// Сворачивание в системный трей вместо убийства активного туннеля и маршрутов
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if !quitting.Load() {
			win.Hide()
			e.Cancel()
		}
	})

	tray := app.SystemTray.New()
	tray.SetIcon(trayIcon)
	tray.SetTooltip("Сирин VPN")
	trayMenu := application.NewMenu()
	trayMenu.Add("Показать / Скрыть").OnClick(func(_ *application.Context) {
		if win.IsVisible() {
			win.Hide()
		} else {
			win.Show()
			win.Focus()
		}
	})
	trayMenu.Add("Подключить / Отключить").OnClick(func(_ *application.Context) {
		go func() {
			st := appService.GetStatus()
			if state, _ := st["state"].(string); state == "connected" || state == "connecting" {
				_ = appService.Disconnect()
			} else if k := appService.GetKey(); k != "" {
				_ = appService.Connect(k)
			} else {
				win.Show()
				win.Focus()
			}
		}()
	})
	trayMenu.AddSeparator()
	trayMenu.Add("Выход").OnClick(func(_ *application.Context) {
		quitting.Store(true)
		_ = appService.Disconnect()
		app.Quit()
	})
	tray.SetMenu(trayMenu)
	tray.OnClick(func() {
		win.Show()
		win.Focus()
	})

	if cfg, err := LoadConfig(); err == nil && cfg != nil && cfg.AutoConnect && cfg.Key != "" {
		go func(k string) {
			time.Sleep(400 * time.Millisecond)
			_ = appService.Connect(k)
		}(cfg.Key)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		quitting.Store(true)
		_ = appService.Disconnect()
		app.Quit()
	}()

	err := app.Run()
	if err != nil {
		log.Fatal(err)
	}
}
