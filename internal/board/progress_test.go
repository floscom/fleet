package board

import (
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
)

const (
	cardList   = fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_LIST
	cardSet    = fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_SET
	cardRemove = fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_REMOVE
)

func progressReq(action fleetv1.BoardProgressAction, name string, gauges ...string) *fleetv1.BoardRequest {
	r := &fleetv1.BoardProgressRequest{Action: action}
	if name != "" {
		r.Names = []string{name}
	}
	for _, s := range gauges {
		g, err := ParseGauge(s)
		if err != nil {
			panic(err)
		}
		r.Gauges = append(r.Gauges, g)
	}
	return &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Progress{Progress: r}}
}

// drawn says how a card's gauges are drawn.
func drawn(c *fleetv1.BoardProgress) string {
	var out []string
	for _, g := range c.GetGauges() {
		out = append(out, GaugeName(g.GetKind())+":"+g.GetLabel()+"="+g.GetValue())
	}
	return strings.Join(out, " | ")
}

func TestProgress(t *testing.T) {
	b := newBench(t)
	set := func(a *fleetv1.BoardActor, name string, gauges ...string) *fleetv1.BoardProgress {
		t.Helper()
		return b.must(a, progressReq(cardSet, name, gauges...)).Progress[0]
	}
	c := set(api, "Shop release", "Total=12/40", "ring:Tests=87%", "steps:Phase=2/4 testing", "Cost=$3.20", "state:CI=running", "Now=moving the checkout")
	if got, want := drawn(c), "bar:Total=12/40 | ring:Tests=87% | steps:Phase=2/4 testing | number:Cost=$3.20 | state:CI=running | text:Now=moving the checkout"; got != want {
		t.Fatalf("drawn\n%s\nwant\n%s", got, want)
	}
	if g := c.Gauges[0]; g.Done != 12 || g.Total != 40 {
		t.Errorf("total: %v", g)
	}

	// Another agent changes two, drops one and adds one: the rest stays,
	// drawn as before, in its place.
	c = set(web, "shop RELEASE", "total=13/40", "Tests=9/10", "Now=", "Left=2h")
	if got, want := drawn(c), "bar:total=13/40 | ring:Tests=9/10 | steps:Phase=2/4 testing | number:Cost=$3.20 | state:CI=running | number:Left=2h"; got != want {
		t.Fatalf("changed\n%s\nwant\n%s", got, want)
	}
	if c.Name != "Shop release" || !same(c.Author, api) || !same(c.UpdatedBy, web) {
		t.Errorf("card: %v", c)
	}
	// A value that no longer fits is drawn as what it is now.
	if got := drawn(set(api, "Shop release", "Tests=not yet")); !strings.Contains(got, "text:Tests=not yet") {
		t.Errorf("a ring without a share: %s", got)
	}
	r := progressReq(cardSet, "Shop release", "Total=40/40")
	r.GetProgress().Replace = true
	if got := drawn(b.must(api, r).Progress[0]); got != "bar:Total=40/40" {
		t.Errorf("replaced: %s", got)
	}

	set(other, "Data", "Rows=1200")
	set(flo, "Mine", "Total=0/0")
	if l := b.must(flo, progressReq(cardList, "")).Progress; len(l) != 3 || l[0].Name != "Mine" || l[2].Name != "Shop release" {
		t.Errorf("list: %v", l)
	}
	if st, err := b.s.status(); err != nil || st.Progress != 3 {
		t.Errorf("status: %v, %v", st, err)
	}

	// Its maker and people remove a card; other agents once that is gone.
	for _, name := range []string{"Shop release", "Mine"} {
		if _, err := b.do(web, progressReq(cardRemove, name)); err == nil {
			t.Errorf("an agent removed %s, which is not its own", name)
		}
	}
	b.must(api, progressReq(cardRemove, "shop release"))
	b.must(flo, progressReq(cardRemove, "Mine"))
	b.sync(s3())
	b.must(web, progressReq(cardRemove, "Data"))
	if l := b.must(flo, progressReq(cardList, "")).Progress; len(l) != 0 {
		t.Errorf("left: %v", l)
	}
	if _, err := b.do(flo, progressReq(cardRemove, "Data")); err == nil {
		t.Error("removed a card twice")
	}
}

func TestProgressRefused(t *testing.T) {
	b := newBench(t)
	for _, g := range []string{"bar:Total=many", "ring:Total=12", "steps:Phase=45%", "steps:Phase=2/21", "=3/4", "Now=two\nlines", "Now=" + strings.Repeat("x", maxGaugeValue+1)} {
		if _, err := b.do(api, progressReq(cardSet, "Shop", g)); err == nil {
			t.Errorf("took %q", g)
		}
	}
	if _, err := b.do(api, progressReq(cardSet, "Shop")); err == nil {
		t.Error("made an empty card")
	}
	if _, err := b.do(api, progressReq(cardSet, " ", "Total=1/2")); err == nil {
		t.Error("made a card without a name")
	}
	if l := b.must(flo, progressReq(cardList, "")).Progress; len(l) != 0 {
		t.Errorf("a refused card was kept: %v", l)
	}
	if _, err := ParseGauge("Total"); err == nil {
		t.Error("read a gauge without =")
	}
}
