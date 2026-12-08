// Copyright 2026 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tray

import (
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"github.com/stretchr/testify/require"
)

type shutdownDriver struct {
	fyne.Driver
	queued []func()
}

func (d *shutdownDriver) DoFromGoroutine(fn func(), _ bool) {
	d.queued = append(d.queued, fn)
}

type shutdownApp struct {
	fyne.App
	driver *shutdownDriver
	quits  int
}

func (a *shutdownApp) Driver() fyne.Driver { return a.driver }
func (a *shutdownApp) Quit()               { a.quits++ }

func TestShutdownDispatchesQuitToUIThread(t *testing.T) {
	base := test.NewApp()
	app := &shutdownApp{App: base, driver: &shutdownDriver{Driver: base.Driver()}}
	fyne.SetCurrentApp(app)
	t.Cleanup(func() { fyne.SetCurrentApp(base) })
	trayApp := &App{fyneApp: app, quitChan: make(chan struct{})}

	trayApp.Shutdown()

	require.Zero(t, app.quits, "shutdown must not close GLFW windows on its caller's thread")
	require.Len(t, app.driver.queued, 1)
	app.driver.queued[0]()
	require.Equal(t, 1, app.quits)
	trayApp.Shutdown()
	require.Len(t, app.driver.queued, 1, "quit is scheduled only once")
}
