package board

// The progress view: cards that say how far some work is, for the people
// who follow it. Whoever does the work sets a card's gauges by label, as
// often as something changed; nothing is kept of what they were before.

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	fleetv1 "fleet/gen/fleetv1"
)

const (
	maxCards  = 100
	maxGauges = 24
	maxSteps  = 20
	// In characters.
	maxCardName   = 60
	maxLabel      = 40
	maxGaugeValue = 120
	maxCardNote   = 500
	// maxFigure is the longest value drawn as a number unasked.
	maxFigure = 12
)

const progressSchema = `
CREATE TABLE IF NOT EXISTS progress (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE COLLATE NOCASE,
	data TEXT NOT NULL          -- fleetv1.BoardProgress as JSON
);
`

const (
	gaugeAuto   = fleetv1.BoardGaugeKind_BOARD_GAUGE_KIND_UNSPECIFIED
	gaugeBar    = fleetv1.BoardGaugeKind_BOARD_GAUGE_KIND_BAR
	gaugeRing   = fleetv1.BoardGaugeKind_BOARD_GAUGE_KIND_RING
	gaugeSteps  = fleetv1.BoardGaugeKind_BOARD_GAUGE_KIND_STEPS
	gaugeNumber = fleetv1.BoardGaugeKind_BOARD_GAUGE_KIND_NUMBER
	gaugeText   = fleetv1.BoardGaugeKind_BOARD_GAUGE_KIND_TEXT
)

// GaugeName is a gauge's kind in a word: "bar".
func GaugeName(k fleetv1.BoardGaugeKind) string {
	return strings.ToLower(strings.TrimPrefix(k.String(), "BOARD_GAUGE_KIND_"))
}

// ParseGauge reads a gauge as the CLI takes it: "Total=12/40", or with its
// kind "ring:Total=12/40". Without a value it is one to remove.
func ParseGauge(s string) (*fleetv1.BoardGauge, error) {
	label, value, ok := strings.Cut(s, "=")
	if !ok {
		return nil, errf(Invalid, "%q is no gauge: write label=value, as in Total=12/40", s)
	}
	g := &fleetv1.BoardGauge{Label: strings.TrimSpace(label), Value: strings.TrimSpace(value)}
	if name, rest, ok := strings.Cut(g.Label, ":"); ok {
		if k := fleetv1.BoardGaugeKind_value["BOARD_GAUGE_KIND_"+strings.ToUpper(name)]; k != 0 {
			g.Kind, g.Label = fleetv1.BoardGaugeKind(k), strings.TrimSpace(rest)
		}
	}
	return g, nil
}

var (
	partValue   = regexp.MustCompile(`^(\d{1,15}(?:\.\d+)?)\s*(?:%|/\s*(\d{1,15}(?:\.\d+)?))(?:$|[\s,;:(])`)
	figureValue = regexp.MustCompile(`^[-+~<>]?\p{Sc}?\d`)
)

// part reads "12/40" and "45%" at the start of value.
func part(value string) (done, total float64, ok bool) {
	m := partValue.FindStringSubmatch(value)
	if m == nil {
		return 0, 0, false
	}
	done, _ = strconv.ParseFloat(m[1], 64)
	total = 100
	if m[2] != "" {
		total, _ = strconv.ParseFloat(m[2], 64)
	}
	return done, total, true
}

// fitGauge checks g and settles how it is drawn; was is how the gauge of
// its label was so far.
func fitGauge(g *fleetv1.BoardGauge, was fleetv1.BoardGaugeKind) (*fleetv1.BoardGauge, error) {
	out := &fleetv1.BoardGauge{Label: g.GetLabel(), Kind: g.GetKind(), Value: g.GetValue()}
	if err := checkLine(out.Value, "the value of "+out.Label, maxGaugeValue); err != nil {
		return nil, err
	}
	done, total, isPart := part(out.Value)
	steps := isPart && total >= 1 && total <= maxSteps && total == float64(int(total)) && !strings.Contains(strings.Fields(out.Value)[0], "%")
	fits := func(k fleetv1.BoardGaugeKind) bool {
		switch k {
		case gaugeBar, gaugeRing:
			return isPart
		case gaugeSteps:
			return steps
		}
		_, known := fleetv1.BoardGaugeKind_name[int32(k)]
		return known && k != gaugeAuto
	}
	switch {
	case out.Kind == gaugeAuto && fits(was) && (was != gaugeText || !isPart):
		out.Kind = was
	case out.Kind == gaugeAuto && isPart:
		out.Kind = gaugeBar
	case out.Kind == gaugeAuto && figureValue.MatchString(out.Value) && utf8.RuneCountInString(out.Value) <= maxFigure:
		out.Kind = gaugeNumber
	case out.Kind == gaugeAuto:
		out.Kind = gaugeText
	case out.Kind == gaugeSteps && !steps:
		return nil, errf(Invalid, "steps need a value like 2/4, of at most %d: %s is %q", maxSteps, out.Label, out.Value)
	case (out.Kind == gaugeBar || out.Kind == gaugeRing) && !isPart:
		return nil, errf(Invalid, "a %s needs a value like 12/40 or 45%%: %s is %q", GaugeName(out.Kind), out.Label, out.Value)
	case !fits(out.Kind):
		return nil, errf(Invalid, "this board does not know that kind of gauge (is its machine's fleet older?)")
	}
	if out.Kind == gaugeBar || out.Kind == gaugeRing || out.Kind == gaugeSteps {
		out.Done, out.Total = done, total
	}
	return out, nil
}

// checkLine turns down what is no single line of at most limit characters.
func checkLine(s, what string, limit int) error {
	switch {
	case s == "":
		return errf(Invalid, "%s is empty", what)
	case !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl):
		return errf(Invalid, "%s must be one line of plain text", what)
	case utf8.RuneCountInString(s) > limit:
		return errf(Invalid, "%s is too long: at most %d characters", what, limit)
	}
	return nil
}

func (s *Store) progressOp(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.BoardProgressRequest) (*fleetv1.BoardResponse, error) {
	switch r.GetAction() {
	case fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_LIST:
		list, err := s.cards()
		return &fleetv1.BoardResponse{Progress: list}, err
	case fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_SET:
		return s.setCard(ctx, a, r)
	case fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_REMOVE:
		return s.removeCards(ctx, a, r.GetNames())
	}
	return nil, errf(Invalid, "this board does not know what to do with the progress card (is its machine's fleet older?)")
}

func (s *Store) cards() ([]*fleetv1.BoardProgress, error) {
	rows, err := s.db.Query("SELECT data FROM progress ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fleetv1.BoardProgress
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		c := &fleetv1.BoardProgress{}
		if err := unmarshal(data, c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// card reads the card name, nil if there is none.
func (x *tx) card(name string) (*fleetv1.BoardProgress, error) {
	var data string
	err := x.QueryRow("SELECT data FROM progress WHERE name = ?", name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c := &fleetv1.BoardProgress{}
	return c, unmarshal(data, c)
}

func (s *Store) setCard(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.BoardProgressRequest) (*fleetv1.BoardResponse, error) {
	if len(r.GetNames()) != 1 {
		return nil, errf(Invalid, "name one card to set")
	}
	name := strings.TrimSpace(r.GetNames()[0])
	if err := checkLine(name, "the card's name", maxCardName); err != nil {
		return nil, err
	}
	note := strings.TrimSpace(r.GetNote())
	if note != "" {
		if err := checkLine(note, "the note", maxCardNote); err != nil {
			return nil, err
		}
	}
	resp := &fleetv1.BoardResponse{}
	err := s.write(ctx, func(x *tx) error {
		c, err := x.card(name)
		if err != nil {
			return err
		}
		if c == nil {
			var n int
			if err := x.QueryRow("SELECT count(*) FROM progress").Scan(&n); err != nil {
				return err
			}
			if n >= maxCards {
				return errf(Invalid, "there are %d progress cards already: remove some that are over (fleet progress rm)", n)
			}
			c = &fleetv1.BoardProgress{Name: name, Author: brief(a), CreatedAtMs: x.now}
		}
		was := c.Gauges
		if r.GetReplace() {
			c.Gauges = nil
		}
		for _, g := range r.GetGauges() {
			if err := checkLine(g.GetLabel(), "a gauge's label", maxLabel); err != nil {
				return err
			}
			this := func(o *fleetv1.BoardGauge) bool { return strings.EqualFold(o.GetLabel(), g.GetLabel()) }
			if g.GetValue() == "" {
				c.Gauges = slices.DeleteFunc(c.Gauges, this)
				continue
			}
			kind := gaugeAuto
			if i := slices.IndexFunc(was, this); i >= 0 {
				kind = was[i].GetKind()
			}
			fit, err := fitGauge(g, kind)
			if err != nil {
				return err
			}
			if i := slices.IndexFunc(c.Gauges, this); i >= 0 {
				c.Gauges[i] = fit
			} else {
				c.Gauges = append(c.Gauges, fit)
			}
		}
		if r.Note != nil {
			c.Note = note
		}
		switch {
		case len(c.Gauges) > maxGauges:
			return errf(Invalid, "a card has at most %d gauges", maxGauges)
		case len(c.Gauges) == 0 && c.Note == "":
			return errf(Invalid, "the card %q would be empty: give it a gauge, as in Total=12/40, or remove it (fleet progress rm)", c.Name)
		}
		c.UpdatedBy, c.UpdatedAtMs = brief(a), x.now
		resp.Progress = []*fleetv1.BoardProgress{c}
		_, err = x.Exec("INSERT INTO progress (name, data) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET data = excluded.data", c.Name, marshal(c))
		return err
	})
	return resp, err
}

func (s *Store) removeCards(ctx context.Context, a *fleetv1.BoardActor, names []string) (*fleetv1.BoardResponse, error) {
	if len(names) == 0 {
		return nil, errf(Invalid, "name the cards to remove")
	}
	resp := &fleetv1.BoardResponse{}
	err := s.write(ctx, func(x *tx) error {
		for _, name := range names {
			name = strings.TrimSpace(name)
			c, err := x.card(name)
			if err != nil {
				return err
			}
			if c == nil {
				return errf(NotFound, "no progress card %q", name)
			}
			// What an agent that is gone left behind, any other may clear.
			if by := c.GetAuthor(); !person(a) && !same(by, a) && (person(by) || s.running(by)) {
				return errf(Denied, "the card %q was made by %s: only they and people remove it", c.Name, ActorName(by))
			}
			if _, err := x.Exec("DELETE FROM progress WHERE name = ?", name); err != nil {
				return err
			}
			resp.Progress = append(resp.Progress, c)
		}
		return nil
	})
	return resp, err
}
