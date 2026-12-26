//go:build uicheck

package node

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Miks221/tether-public/web"
)

func TestPWAInstallGuide(tester *testing.T) {
	server := httptest.NewServer(web.Handler())
	tester.Cleanup(server.Close)
	page := launchBrowser(tester, findBrowser(tester)).openPage(tester)
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(server.URL + "/install?ui=" + theme)
		page.until("installation guide", `document.title==='安装 Tether'&&document.getElementById('install-copy')?.disabled&&document.getElementById('install-host').value===''`, uiWait)
		page.fill("own relay", "#install-host", "https://relay.example.com/")
		page.until("node command", `document.getElementById('install-command').textContent==='curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh | sh -s -- node --relay https://relay.example.com'&&!document.getElementById('install-copy').disabled`, uiWait)
		page.click("relay role", "#install-relay-tab", "中继服务器")
		page.until("relay command", `document.getElementById('install-command').textContent.endsWith('relay --host relay.example.com')&&document.getElementById('install-check').textContent==='sudo tether setup check --relay'`, uiWait)
		page.eval(`document.getElementById('install-relay-tab').focus(); true`)
		pressKey(page, "ArrowLeft", "ArrowLeft", 37)
		page.until("keyboard roles", `document.activeElement.id==='install-node-tab'&&document.activeElement.getAttribute('aria-selected')==='true'`, uiWait)
		for _, invalid := range []string{"https://relay.example.com/?debug=1", "relay.example.com;id", "http://relay.example.com", "https://user:pass@relay.example.com", "relay.example.com/unknown"} {
			page.fill("invalid relay", "#install-host", invalid)
			page.until("unsafe domain rejected", `document.getElementById('install-copy').disabled&&!document.getElementById('install-error').hidden`, uiWait)
		}
		page.fill("valid relay", "#install-host", "relay.example.com")
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{1060, 694, 390, 320} {
				page.desktop = width > 690
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.until("guide fits viewport", `document.documentElement.scrollWidth<=innerWidth+1&&document.getElementById('install-host').getBoundingClientRect().right<=innerWidth`, uiWait)
				if width == 1060 || width == 390 {
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("install-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
			}
		}
		page.clean("installation guide " + theme)
	}
}
