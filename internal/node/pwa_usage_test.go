//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
)

// TestPWAUsageGauge: the dial sits left of 继续 (left of send when the host
// has no 继续). The popover draws the phone's cache first, then the node's
// answer. A refusal the page asked for by itself is not asked again and is
// not toasted.
func TestPWAUsageGauge(t *testing.T) {
	p := pairedHostsPage(t)
	var once sync.Once
	release := make(chan struct{})
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	p.n.Handle("usage.get", func(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
		var req struct {
			App string `json:"app"`
		}
		_ = json.Unmarshal(args, &req)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return map[string]any{
			"app": req.App, "plan": "新套餐",
			"fetched_at": time.Now().UTC().Format(time.RFC3339),
			"source":     "official",
			"meters":     []any{map[string]any{"id": "total", "label": "总计", "percent": 40}},
		}, nil
	})
	// Fold the cached report into whatever the page writes, including the
	// flush it does as this document goes away, then load that document again
	// so the gauge reads the cache before it asks.
	p.eval(`(() => {
	  const id = JSON.parse(localStorage.getItem("tether.v2")).current;
	  const epoch = "usage-fixture";
	  localStorage.setItem("tether.usage.cursor." + id, epoch);
	  const orig = localStorage.setItem.bind(localStorage);
	  const plant = (v) => {
	    const c = JSON.parse(v || "{}");
	    const entry = c[id] && typeof c[id] === "object" ? c[id] : {};
	    entry.usage = Object.assign({}, entry.usage, { cursor: { app: "cursor", epoch, plan: "缓存套餐", fetched_at: new Date().toISOString(), source: "official", meters: [{ id: "total", label: "总计", percent: 12 }] } });
	    c[id] = entry;
	    return JSON.stringify(c);
	  };
	  localStorage.setItem = function (k, v) { return orig(k, k === "tether.cache.v1" ? plant(v) : v); };
	  localStorage.setItem("tether.cache.v1", localStorage.getItem("tether.cache.v1") || "{}");
	})()`)
	p.navigate(p.url)
	p.until("list again", `location.hash === "#/" && document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)

	p.click("open", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
	p.until("gauge", `location.hash === "#/c/`+uiConv+`" && document.querySelector(".usage-gauge svg path")`, uiWait)
	var left bool
	p.evalInto(`(() => {
	  const g = document.querySelector(".usage-gauge").getBoundingClientRect();
	  const c = [...document.querySelectorAll(".composer .row > .btn")].find((b) => b.textContent.trim() === "让它继续").getBoundingClientRect();
	  return g.right <= c.left + 1 && document.querySelector(".usage-gauge svg path").getAttribute("stroke") === "currentColor";
	})()`, &left)
	if !left {
		t.Fatal("the dial is not left of 让它继续, or its stroke is not currentColor")
	}
	p.click("gauge", ".usage-gauge", "")
	p.until("cached plan", `!document.querySelector(".usage-pop").hidden && document.querySelector(".usage-pop").textContent.includes("缓存套餐")`, uiWait)
	if n := p.asked("usage.get"); n > 1 {
		t.Fatalf("usage.get was sent %d times while the answer was still out", n)
	}
	once.Do(func() { close(release) })
	p.until("fresh plan", `document.querySelector(".usage-pop").textContent.includes("新套餐") && !document.querySelector(".usage-pop").textContent.includes("缓存套餐")`, uiWait)
	if n := p.asked("usage.get"); n != 1 {
		t.Fatalf("cursor asked usage.get %d times", n)
	}
	p.click("close", ".usage-gauge", "")
	p.until("popover closed", `document.querySelector(".usage-pop").hidden`, uiWait)

	p.click("back", "#view .head a", "返回")
	p.until("list", `location.hash === "#/"`, uiWait)
	p.pickHost("codex")
	p.click("codex", `#conv-list a[href$="`+hostCodexA+`"]`, "")
	p.until("codex gauge", `location.hash === "#/codex/`+hostCodexA+`" && document.querySelector(".usage-gauge")`, uiWait)
	var beside bool
	p.evalInto(`(() => {
	  const g = document.querySelector(".usage-gauge").getBoundingClientRect();
	  const s = document.querySelector(".composer .send-button").getBoundingClientRect();
	  const cont = [...document.querySelectorAll(".composer .btn")].some((b) => b.textContent.trim() === "让它继续");
	  return !cont && g.right <= s.left + 1;
	})()`, &beside)
	if !beside {
		t.Fatal("on Codex the dial is not left of send, or 让它继续 is shown")
	}

	p.click("back", "#view .head a", "返回")
	p.until("codex list", `location.hash === "#/"`, uiWait)
	p.pickHost("cursor")
	p.until("cursor row", `document.querySelector('#conv-list a.conv[href="#/c/`+uiConv+`"]')`, uiWait)
	before := p.asked("usage.get")
	p.grants(nil, []capability.Action{capability.UsageGet})
	p.click("open again", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
	p.until("refused once", fmt.Sprintf(`window.__tetherActions.filter((a) => a === "usage.get").length === %d && (document.querySelector(".usage-pop")?.textContent || "").includes("usage.get")`, before+1), uiWait)
	var toasted bool
	p.evalInto(`!document.getElementById("toast").hidden && document.getElementById("toast").textContent.includes("usage.get")`, &toasted)
	if toasted {
		t.Fatal("an automatic refusal was toasted")
	}
	if got := p.asked("usage.get"); got != before+1 {
		t.Fatalf("usage.get after a refusal: %d, want %d", got, before+1)
	}
}

// TestPWAUsageCard draws included spend as dollars, bonus without a bar, and
// the encrypted-token explanation with the age of the last success.
func TestPWAUsageCard(t *testing.T) {
	p := pairedHostsPage(t)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	var n atomic.Int32
	old := time.Now().Add(-8 * 24 * time.Hour).UTC().Format(time.RFC3339)
	p.n.Handle("usage.get", func(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
		var req struct {
			App string `json:"app"`
		}
		_ = json.Unmarshal(args, &req)
		rep := map[string]any{
			"app": req.App, "account": "do***@example.com", "plan": "Pro",
			"fetched_at": time.Now().UTC().Format(time.RFC3339),
			"source":     "official",
			"meters": []any{
				map[string]any{"id": "auto", "label": "Cursor 模型", "percent": 34.67},
				map[string]any{"id": "api", "label": "其它模型", "percent": 100},
				map[string]any{"id": "total", "label": "总计", "percent": 36.32},
				map[string]any{"id": "spend", "label": "本期花费", "used": 20, "limit": 20, "unit": "usd"},
				map[string]any{"id": "bonus", "label": "奖励额度（不计费）", "used": 147.52, "unit": "usd"},
				map[string]any{"id": "ondemand", "label": "按需未开启"},
			},
		}
		if n.Add(1) > 1 {
			rep["fetched_at"] = old
			rep["error"] = "unavailable"
			rep["reason"] = "source_encrypted"
		}
		return rep, nil
	})
	p.click("open", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
	p.until("gauge", `location.hash === "#/c/`+uiConv+`" && document.querySelector(".usage-gauge")`, uiWait)
	p.click("gauge", ".usage-gauge", "")
	p.until("money", `(() => {
	  const pop = document.querySelector(".usage-pop");
	  if (!pop || pop.hidden) return false;
	  const spend = [...pop.querySelectorAll(".usage-meter")].find((r) => r.querySelector(".usage-label")?.textContent === "本期花费");
	  const bonus = [...pop.querySelectorAll("p.usage-kv")].find((r) => r.textContent.includes("奖励额度（不计费）"));
	  const demand = [...pop.querySelectorAll("p.usage-kv")].find((r) => r.textContent.includes("按需未开启"));
	  return !!spend && spend.querySelector(".usage-num")?.textContent === "$20 / $20" && !!spend.querySelector("meter.usage-bar") &&
	    !!bonus && !bonus.querySelector("meter") && bonus.textContent.includes("$147.52") &&
	    !!demand && !demand.querySelector("meter") &&
	    !pop.textContent.includes("没开或没装") && !pop.textContent.includes("837");
	})()`, uiWait)
	p.holds("timestamp and refresh at the top right", `(() => {
	  const top = document.querySelector(".usage-heading"), b = top?.querySelector(".usage-refresh");
	  if (!b || !b.textContent.includes("刚刚") || !b.querySelector(".icon-refresh")) return false;
	  const r = b.getBoundingClientRect(), h = top.getBoundingClientRect();
	  return top === top.parentElement.firstElementChild && Math.abs(h.right - r.right) < 1 && r.top >= h.top-1 && r.bottom <= h.bottom+1;
	})()`)
	p.click("refresh", ".usage-refresh", "")
	p.until("reason", `(() => {
	  const t = document.querySelector(".usage-pop")?.textContent || "";
	  return t.includes("上次成功读取是") && t.includes("Cursor 登录已加密") && document.querySelector(".usage-account")?.getAttribute("href")==="#/tools/accounts" && t.includes("$20 / $20") && !t.includes("没开或没装");
	})()`, uiWait)
	dir := screenshotDir(t)
	p.viewport(390, 844)
	p.screenshot(filepath.Join(dir, "usage-390-light.png"), 390, 844)
}

// No marker exists in either tab. Switching while quota is exhausted cannot
// produce a storage event; the first tab must still cancel its pending read.
func TestPWAUsageQuotaAcrossTabs(t *testing.T) {
	p := pairedHostsPage(t)
	other := &cdpPage{t: t, c: p.c}
	var target struct{ TargetID string }
	var session struct{ SessionID string }
	other.callInto("Target.createTarget", map[string]any{"url": "about:blank"}, &target)
	other.callInto("Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &session)
	other.s = session.SessionID
	other.call("Page.enable", nil)
	other.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": cspWatch})
	other.navigate(p.url)
	other.until("second tab paired", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	for _, tab := range []*cdpPage{p.cdpPage, other} {
		tab.eval(`(async()=>{
          const src=document.querySelector('script[type=module]').src;
          const load=name=>import(src.replace('/app.js?', '/'+name+'.js?'));
          const store=await load('store'), usage=await load('usage');
          const id=JSON.parse(localStorage.getItem(store.STORE)).current, key=store.cursorEpochKey(id);
          const set=Storage.prototype.setItem;
          Storage.prototype.setItem=function(k,v){
            if(k===key) throw new DOMException('test','QuotaExceededError');
            return set.call(this,k,v);
          };
          window.rig={store,usage,id,key,link:{node:{id}},restore:()=>Storage.prototype.setItem=set};
          return true;
        })()`)
	}
	p.eval(`(()=>{
      const x=window.rig;
      x.waiting=new Promise(r=>x.end=r);
      const {button,pop}=x.usage.usageControl({host:'cursor',link:x.link,call:()=>x.waiting});
      document.body.append(button,pop);
      x.epoch=x.store.cursorEpoch(localStorage,x.id);return true;
    })()`)
	p.holds("initially no marker", `!localStorage.getItem(rig.key) && !!document.querySelector('#usage-pop [aria-busy]')`)
	other.eval(`(async()=>{await rig.usage.cursorUsageChanged(rig.link,null);return true})()`)
	p.until("another tab canceled the old read", `!document.querySelector('#usage-pop [aria-busy]') && rig.epoch!==rig.store.cursorEpoch(localStorage,rig.id)`, uiWait)
	p.holds("no late display or cache after recovery", `(async()=>{
      const x=window.rig;x.restore();x.end({app:'cursor',plan:'Late old plan'});await x.waiting;
      x.store.flush(localStorage);
      return !x.store.usageOf(localStorage,x.id,'cursor') && !document.querySelector('#usage-pop').textContent.includes('Late old plan');
    })()`)
	other.eval(`rig.restore();true`)
	other.clean("switch under quota pressure")
	p.clean("cross-tab usage cancellation")
}

// Failure to save either the marker or the cache must not revive old numbers.
func TestPWAUsageStorageFull(t *testing.T) {
	p := pairedHostsPage(t)
	var result string
	p.evalInto(`(async()=>{
      const src=document.querySelector('script[type=module]').src;
      const load=name=>import(src.replace('/app.js?', '/'+name+'.js?'));
      const store=await load('store'), usage=await load('usage');
      const storage=localStorage, id=JSON.parse(storage.getItem(store.STORE)).current;
      const link={node:{id}}, key=store.cursorEpochKey(id), get=()=>store.usageOf(storage,id,'cursor');
      const old=store.cursorEpoch(storage,id), make=plan=>({app:'cursor',plan});
      store.putUsage(storage,id,make('Previous'),old);
      store.putUsage(storage,id,{app:'codex',plan:'Other'});store.flush(storage);
      const stale=storage.getItem(store.CACHE);
      let finish;const pending=new Promise(r=>finish=r);
      const {pop,button}=usage.usageControl({host:'cursor',link,call:()=>pending});
      document.body.append(button,pop);
      if (!pop.textContent.includes('Previous')) return 'missing initial card';
      const set=Storage.prototype.setItem;
      try {
        Storage.prototype.setItem=function(k,v){
          if(k===key || k===store.CACHE) throw new DOMException('test','QuotaExceededError');
          return set.call(this,k,v);
        };
        await usage.cursorUsageChanged(link,null);
        finish(make('Late'));await pending;
        if (get() || pop.textContent.includes('Previous') || pop.textContent.includes('Late') || pop.querySelector('[aria-busy]')) return 'old card after quota error';
        if (store.cursorEpoch(storage,id)===old || storage.getItem(key)===old) return 'unchanged generation';
      } finally { Storage.prototype.setItem=set; }
      storage.setItem(store.CACHE,stale);
      store.putUsage(storage,id,make('Late retry'),old);
      if (get() || store.usageOf(storage,id,'codex')?.plan!=='Other') return 'stale flush or lost unrelated report';
      const fresh=await import(src.replace('/app.js?', '/store.js?fresh=1&'));
      if (fresh.usageOf(storage,id,'cursor')) return 'old report on reload';
      await usage.cursorUsageChanged(link,async()=>make('Current'));
      if (get()?.plan!=='Current' || !pop.textContent.includes('Current')) return 'could not recover';
      pop.remove();button.remove();return 'ok';
    })()`, &result)
	if result != "ok" {
		t.Fatal(result)
	}
	p.clean("usage storage quota")
}

// Drive the same versioned modules as the page. Deferred promises exercise a
// switch overtaking the gauge's first read and a second switch overtaking the first.
func TestPWAUsageLoginIsolation(t *testing.T) {
	p := pairedHostsPage(t)
	var result string
	p.evalInto(`(async()=>{
      const src=document.querySelector('script[type=module]').src;
      const load=name=>import(src.replace('/app.js?', '/'+name+'.js?'));
      const store=await load('store'), usage=await load('usage'), hosts=await load('hosts');
      const storage=localStorage, id=JSON.parse(storage.getItem(store.STORE)).current;
      const link={node:{id},denied:new Set()}, get=()=>store.usageOf(storage,id,'cursor');
      const make=plan=>({app:'cursor',plan,fetched_at:new Date().toISOString()});
      const put=plan=>store.putUsage(storage,id,make(plan),store.cursorEpoch(storage,id));
      put('Previous'); store.putUsage(storage,id,{app:'codex',plan:'Other app'});
      store.putUsage(storage,'other-node',{app:'kiro',plan:'Other node'});
      const deferred=()=>{let finish;const promise=new Promise(r=>finish=r);return {finish,read:()=>promise}};
      const a=deferred(),b=deferred(),c=deferred();
      const {pop,button}=usage.usageControl({host:'cursor',link,call:a.read});
      document.body.append(button,pop);button.click();
      if (!pop.textContent.includes('Previous')) return 'no initial cache';
      const bDone=usage.cursorUsageChanged(link,b.read);
      if (get() || pop.textContent.includes('Previous')) return 'old report not removed';
      const cDone=usage.cursorUsageChanged(link,c.read);
      c.finish({...make('Current'),error:'unavailable',reason:'source_device_bound',privateField:'ignore'}); await cDone;
      b.finish(make('Superseded')); await bDone; a.finish(make('Late'));await a.read();
      if (get()?.plan!=='Current' || get().reason!=='source_device_bound' || get().privateField || !pop.textContent.includes('Current')) return 'late response overwrote current';
      if (store.usageOf(storage,id,'codex')?.plan!=='Other app' || store.usageOf(storage,'other-node','kiro')?.plan!=='Other node') return 'other cache removed';
      let calls=0;link.denied.add('unauthorized:usage.get');link.call=()=>{calls++;return make('Refused')};
      await usage.cursorUsageChanged(link,()=>hosts.callGuarded(link,'usage.get',{app:'cursor',refresh:true}));
      if (calls || get() || pop.textContent.includes('Current')) return 'refused read';
      put('Prior'); const stale=deferred(),waiting=usage.cursorUsageChanged(link,stale.read);
      const key=store.cursorEpochKey(id); storage.setItem(key,'another-tab');
      window.dispatchEvent(new StorageEvent('storage',{key}));
      stale.finish(make('Old tab'));await waiting;
      if (get() || pop.textContent.includes('Old tab')) return 'other tab epoch';
      put('Before forget'); const slow=deferred(),back=usage.cursorUsageChanged(link,slow.read);
      const state=JSON.parse(storage.getItem(store.STORE));store.removeNode(state,id);store.save(storage,state);store.dropNodeCache(storage,id);
      slow.finish(make('Forgotten')); await back;
      pop.remove();button.remove();
      return get() || storage.getItem(key) ? 'forgotten entry restored' : 'ok';
    })()`, &result)
	if result != "ok" {
		t.Fatal(result)
	}
	p.clean("usage switch isolation")
}
