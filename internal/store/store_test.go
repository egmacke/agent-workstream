package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/egmacke/agent-tracker/internal/core"
)

func TestManualLinksSurviveSync(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	snap := core.Snapshot{Full: true, Kinds: []string{core.KindStory},
		Items: []core.Item{{ID: "shortcut:w:story:1", Kind: core.KindStory, NativeID: "1"}},
		Links: []core.Link{{Src: "shortcut:w:story:1", Dst: "shortcut:w:epic:9", Kind: core.LinkEpic, Origin: core.OriginProvider}}}
	if err := st.ApplySnapshot("w", "shortcut", snap); err != nil {
		t.Fatal(err)
	}
	_ = st.SetManualLink("w", core.Link{Src: "shortcut:w:story:1", Dst: "session:x", Kind: core.LinkSession}, core.OriginManual)
	_ = st.ReplaceDerivedLinks("w", []core.Link{{Src: "shortcut:w:story:1", Dst: "github:w:pr:2", Kind: core.LinkPR, Origin: core.OriginSuggested}})
	_ = st.SetManualLink("w", core.Link{Src: "shortcut:w:story:1", Dst: "github:w:pr:2", Kind: core.LinkPR}, core.OriginRejected)
	// Resync: provider links replaced, derived links recomputed, manual/rejected kept.
	snap.Links = nil
	if err := st.ApplySnapshot("w", "shortcut", snap); err != nil {
		t.Fatal(err)
	}
	_ = st.ReplaceDerivedLinks("w", []core.Link{{Src: "shortcut:w:story:1", Dst: "github:w:pr:2", Kind: core.LinkPR, Origin: core.OriginSuggested}})
	links, _ := st.Links("w")
	got := map[string]string{}
	for _, l := range links {
		got[l.Dst] = l.Origin
	}
	if got["session:x"] != core.OriginManual || got["github:w:pr:2"] != core.OriginRejected || got["shortcut:w:epic:9"] != "" {
		t.Fatalf("links after resync: %v", got)
	}
}

func TestQueueAndSelectionPersistAcrossRestart(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.db")
	st, _ := Open(p)
	_ = st.SetQueueOrder("tickets", "", []string{"shortcut:w:story:3", "shortcut:w:story:1"})
	pin := true
	until := time.Now().Add(48 * time.Hour)
	_ = st.SetQueueFlags("tickets", "shortcut:w:story:2", &pin, &until, false)
	_ = st.SetSetting("sel.workspace", "w")
	st.Close()

	st, _ = Open(p)
	defer st.Close()
	q, _ := st.Queue("tickets")
	if *q["shortcut:w:story:3"].Rank != 0 || *q["shortcut:w:story:1"].Rank != 1 || !q["shortcut:w:story:2"].Pinned || q["shortcut:w:story:2"].DeferredUntil.Before(time.Now()) {
		t.Fatalf("queue after reopen: %+v", q)
	}
	if st.Setting("sel.workspace") != "w" {
		t.Fatal("selection lost")
	}
}

func TestRetireOnFullSync(t *testing.T) {
	st, _ := Open(filepath.Join(t.TempDir(), "t.db"))
	defer st.Close()
	a := core.Item{ID: "github:w:pr:1", Kind: core.KindPR}
	b := core.Item{ID: "github:w:pr:2", Kind: core.KindPR}
	_ = st.ApplySnapshot("w", "github", core.Snapshot{Full: true, Kinds: []string{core.KindPR}, Items: []core.Item{a, b}})
	_ = st.ApplySnapshot("w", "github", core.Snapshot{Full: false, Items: []core.Item{a}})
	if items, _ := st.Items("w"); len(items) != 2 {
		t.Fatalf("incremental sync must not retire: %d", len(items))
	}
	_ = st.ApplySnapshot("w", "github", core.Snapshot{Full: true, Kinds: []string{core.KindPR}, Items: []core.Item{a}})
	if items, _ := st.Items("w"); len(items) != 1 {
		t.Fatalf("full sync should retire missing: %d", len(items))
	}
}
