package archive

import (
	"bytes"
	"testing"
	"time"
)

func TestManagementPagePublishesServerTimeZone(t *testing.T) {
	t.Setenv("TZ", "Europe/Moscow")
	now := time.Unix(0, 0).In(time.FixedZone("MSK", 3*60*60))
	meta := []byte(`<meta name="usage-time-zone" content="Europe/Moscow" data-offset="10800" />`)
	if !bytes.Contains(managementPage(now), meta) {
		t.Fatal("management page is missing the server timezone and offset")
	}
}

func TestManagementUIContainsBilingualFacetedExperience(t *testing.T) {
	checks := [][]byte{
		[]byte("Projects and repositories"),
		[]byte("项目与代码库"),
		[]byte("Faceted filters"),
		[]byte("分面筛选"),
		[]byte("MutationObserver"),
		[]byte("data-i18n"),
		[]byte("#/sessions/"),
		[]byte("Download this session"),
		[]byte("Parameterized SQL"),
		[]byte("previousPage"),
		[]byte("toolCallsAndResults"),
		[]byte("downloadExport('all')"),
		[]byte("#/sessions/"),
		[]byte("/raw/"),
		[]byte("/tools/"),
		[]byte("/request-context?id="),
		[]byte("/request-view?id="),
		[]byte("extractToolEntriesFromValues"),
		[]byte("goLastSessionPage"),
		[]byte("downloadReady"),
		[]byte("languageHint"),
		[]byte("parent.document.documentElement"),
		[]byte("normalizeKeyHash"),
		[]byte(`name === "key.id" || name === "caller.scope"`),
		[]byte("var displayTitle = duplicate"),
		[]byte("event.key==='Enter'"),
		[]byte("thread_sources"),
		[]byte("/turns?session_id="),
		[]byte("renderTurnProcess"),
		[]byte("openTurnTool"),
		[]byte("backToTurn"),
		[]byte("renderExpandableTurnText"),
		[]byte("turn-text-detail"),
	}
	for _, check := range checks {
		if !bytes.Contains(managementHTML, check) {
			t.Errorf("management UI missing %q", check)
		}
	}
	for _, forbidden := range [][]byte{[]byte("sk-live-"), []byte("cpamp_actual_secret_")} {
		if bytes.Contains(managementHTML, forbidden) {
			t.Errorf("management UI contains credential-like literal %q", forbidden)
		}
	}
	if bytes.Contains(managementHTML, []byte("response.blob()")) {
		t.Error("complete exports must not be buffered in the browser")
	}
	if bytes.Contains(managementHTML, []byte("link.download")) {
		t.Error("download attribute overrides the server-provided JSONL filename")
	}
}
