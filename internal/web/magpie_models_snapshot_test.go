package web

import (
	"net/http"
	"sync"
	"testing"

	"github.com/yaofeng/multica-agent/internal/render"
)

func TestMagpieModelsSnapshotReadsOneConsistentCacheState(t *testing.T) {
	controller := &RuntimeController{}
	binding := magpieCacheBinding{Mode: ConnectionModeInherited, Target: "https://magpie.example"}
	view := &MagpieModelsView{At: "2026-12-24 09:15 UTC+8"}
	models := []render.Model{{ID: "demo/base"}}
	failure := &FailureInfo{Class: FailureServerError, Reason: "gateway unavailable"}
	controller.magpieSetModelsResultWithRender(binding, view, models, nil)

	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				controller.magpieSetModelsResultWithRender(binding, view, models, nil)
			} else {
				controller.magpieSetModelsResultWithRender(binding, nil, nil, failure)
			}
		}
	}()

	for i := 0; i < 2000; i++ {
		snapshot := controller.magpieModelsSnapshot(binding)
		if snapshot.Failure != nil {
			if snapshot.View != nil || len(snapshot.RenderModels) != 0 {
				close(stop)
				writer.Wait()
				t.Fatalf("failed snapshot mixed view/render models: %+v", snapshot)
			}
			continue
		}
		if snapshot.View != view || len(snapshot.RenderModels) != 1 || snapshot.RenderModels[0].ID != "demo/base" {
			close(stop)
			writer.Wait()
			t.Fatalf("success snapshot mixed view/render models: %+v", snapshot)
		}
	}
	close(stop)
	writer.Wait()

	controller.magpieSetModelsResultWithRender(binding, view, models, nil)
	snapshot := controller.magpieModelsSnapshot(binding)
	if len(snapshot.RenderModels) == 1 {
		snapshot.RenderModels[0].ID = "mutated"
	}
	again := controller.magpieModelsSnapshot(binding)
	if len(again.RenderModels) != 1 || again.RenderModels[0].ID != "demo/base" {
		t.Fatalf("snapshot render models aliased the cache: %+v", again.RenderModels)
	}
}

func TestSyncPreparePlanRequiresRenderModelsFromSnapshot(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	snapshot, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	resolved, failure := srv.runtime.magpieResolveBinding(snapshot)
	if failure != nil {
		t.Fatalf("resolve binding: %+v", failure)
	}
	srv.runtime.magpieSetModelsResult(resolved.Binding, &MagpieModelsView{At: "2026-12-24 09:15 UTC+8"}, nil)
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"models"}, "demo/base", ""))
	if code != http.StatusConflict {
		t.Fatalf("preview without render models code=%d payload=%v", code, payload)
	}
	info, _ := payload["failure"].(map[string]any)
	if info == nil || info["class"] != "尚未刷新模型" {
		t.Fatalf("preview without render models failure = %v", payload["failure"])
	}
}
