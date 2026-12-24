package server

import (
	"math"
	"sort"
	"strconv"

	"github.com/git-pkgs/proxy/internal/database"
)

// Donut geometry, in SVG user units. The ring is drawn as a dashed stroke on a
// circle rather than as arc paths: one dash per slice, which makes the 2px
// surface gap between slices fall out of the dash arithmetic.
const (
	donutSize   = 260.0
	donutRadius = 104.0
	donutStroke = 30.0
	// donutGap is the surface-coloured separator between touching slices.
	donutGap = 2.0
	// donutMinSlice keeps a slice that rounds to nothing from vanishing
	// entirely; the legend and table carry its real value.
	donutMinSlice      = 1.5
	donutCircumference = 2 * math.Pi * donutRadius //nolint:mnd // circumference
)

// donutSlices is the most slices the ring will draw. Part-to-whole reads at a
// glance only while the segment count stays small, so past this the tail is
// folded into a single "Other" slice and the full detail lives in the table
// below the chart.
const donutSlices = 6

const otherSliceLabel = "Other"

// DonutSlice is one arc of the ring plus its legend row.
type DonutSlice struct {
	// Index selects the fixed categorical slot. The hues themselves live in
	// the .donut-slot-N and .swatch-N rules in the analytics template, so the
	// validated palette has exactly one definition; slots are assigned here in
	// sequence and never cycled. The cache size ring reuses the slots of the
	// download ring, so an ecosystem has the same hue in both.
	Index    int
	Label    string
	Value    string
	SharePct string
	// Detail is the tooltip's second line: the figures the ring doesn't draw.
	Detail string
	Dash   string
	Gap    string
	Offset string
	// IsOther marks the folded tail, which has no single ecosystem behind it.
	IsOther bool
	// Members lists what was folded in, for the tooltip.
	Members string
}

// DonutView is the whole chart: the ring, its centre figure and its legend.
type DonutView struct {
	Slices []DonutSlice
	// Size, Radius, Stroke and Center are handed to the template so the SVG
	// geometry has exactly one definition.
	Size   string
	Radius string
	Stroke string
	Center string
	// CenterValue is the measure's total across every ecosystem, stated in the
	// middle of the ring.
	CenterValue string
	CenterLabel string
	// Title names the chart for screen readers.
	Title     string
	HasSlices bool
}

// donutMeasure is the figure a ring divides between the ecosystems.
type donutMeasure struct {
	title  string
	center string
	bytes  func(database.EcosystemStats) int64
	detail func(database.EcosystemStats) string
}

var downloadMeasure = donutMeasure{
	title:  "Accumulated download size by ecosystem",
	center: "accumulated download size",
	bytes:  func(e database.EcosystemStats) int64 { return e.DownloadedBytes },
	detail: func(e database.EcosystemStats) string {
		return formatCount(e.Downloads) + " downloads · " + formatSize(e.CacheSize) + " cached"
	},
}

var cacheMeasure = donutMeasure{
	title:  "Cache size by ecosystem",
	center: "cache size",
	bytes:  func(e database.EcosystemStats) int64 { return e.CacheSize },
	detail: func(e database.EcosystemStats) string {
		return formatCount(e.Artifacts) + " artifacts · " + formatSize(e.DownloadedBytes) + " downloaded"
	},
}

// donutView draws the ring of accumulated download size.
func donutView(stats []database.EcosystemStats, totalBytes int64, centerValue string) DonutView {
	return ringView(stats, downloadMeasure, totalBytes, centerValue, nil)
}

// cacheDonutView draws the ring of cache size. The two rings rank the
// ecosystems differently, so this one takes its slots from the download ring.
func cacheDonutView(stats []database.EcosystemStats, totalBytes int64, centerValue string, downloads DonutView) DonutView {
	// The rows arrive ordered by download volume.
	bySize := append([]database.EcosystemStats(nil), stats...)
	sort.SliceStable(bySize, func(i, j int) bool { return bySize[i].CacheSize > bySize[j].CacheSize })
	return ringView(bySize, cacheMeasure, totalBytes, centerValue, downloads.Slices)
}

// ringView folds the per-ecosystem rows into at most donutSlices arcs and
// computes the dash geometry for each. An ecosystem that has a slice in like
// keeps its slot from there.
func ringView(stats []database.EcosystemStats, measure donutMeasure, totalBytes int64, centerValue string, like []DonutSlice) DonutView {
	view := DonutView{
		Size:        trimFloat(donutSize),
		Radius:      trimFloat(donutRadius),
		Stroke:      trimFloat(donutStroke),
		Center:      trimFloat(donutSize / 2), //nolint:mnd // the centre of the viewBox
		CenterValue: centerValue,
		CenterLabel: measure.center,
		Title:       measure.title,
	}

	// Only ecosystems that hold a share get an arc; an ecosystem at zero
	// would be an invisible slice with a legend entry claiming a share it does
	// not have.
	active := make([]database.EcosystemStats, 0, len(stats))
	for _, e := range stats {
		if measure.bytes(e) > 0 {
			active = append(active, e)
		}
	}
	if len(active) == 0 || totalBytes <= 0 {
		return view
	}

	head, tail := active, []database.EcosystemStats(nil)
	if len(active) > donutSlices {
		head, tail = active[:donutSlices-1], active[donutSlices-1:]
	}

	// The byte values go to the geometry next to the slices, so it is driven by
	// the numbers rather than by the rendered text.
	slices := make([]DonutSlice, 0, donutSlices)
	values := make([]int64, 0, donutSlices)
	for _, e := range head {
		bytes := measure.bytes(e)
		values = append(values, bytes)
		slices = append(slices, DonutSlice{
			Label:    ecosystemBadgeLabel(e.Ecosystem),
			Value:    formatSize(bytes),
			SharePct: formatPercent(bytes, totalBytes),
			Detail:   measure.detail(e),
		})
	}

	if len(tail) > 0 {
		var sum database.EcosystemStats
		members := ""
		for i, e := range tail {
			sum.DownloadedBytes += e.DownloadedBytes
			sum.Downloads += e.Downloads
			sum.CacheSize += e.CacheSize
			sum.Artifacts += e.Artifacts
			if i > 0 {
				members += ", "
			}
			members += ecosystemBadgeLabel(e.Ecosystem)
		}
		bytes := measure.bytes(sum)
		values = append(values, bytes)
		slices = append(slices, DonutSlice{
			Label:    otherSliceLabel,
			Value:    formatSize(bytes),
			SharePct: formatPercent(bytes, totalBytes),
			Detail:   measure.detail(sum),
			IsOther:  true,
			Members:  members,
		})
	}

	assignDonutSlots(slices, like)
	applyDonutGeometry(slices, values, totalBytes)
	view.Slices = slices
	view.HasSlices = true
	return view
}

// assignDonutSlots gives every slice its own slot. An ecosystem that is also in
// like keeps the slot it has there, "Other" takes the last one if it is still
// free, and the rest fill the free slots in sequence.
func assignDonutSlots(slices, like []DonutSlice) {
	taken := make(map[int]bool, len(slices))
	assigned := make([]bool, len(slices))
	take := func(i, slot int) {
		slices[i].Index = slot
		taken[slot], assigned[i] = true, true
	}

	slots := make(map[string]int, len(like))
	for _, s := range like {
		if !s.IsOther {
			slots[s.Label] = s.Index
		}
	}
	for i := range slices {
		if slot, ok := slots[slices[i].Label]; ok && !slices[i].IsOther && !taken[slot] {
			take(i, slot)
		}
	}
	if last := len(slices) - 1; slices[last].IsOther && !taken[donutSlices-1] {
		take(last, donutSlices-1)
	}
	next := 0
	for i := range slices {
		if assigned[i] {
			continue
		}
		for taken[next] {
			next++
		}
		take(i, next)
	}
}

// applyDonutGeometry sets each slice's dash length and offset from its value.
func applyDonutGeometry(slices []DonutSlice, values []int64, totalBytes int64) {
	dashes := make([]float64, len(slices))
	widest := 0
	for i := range slices {
		arc := donutCircumference * float64(values[i]) / float64(totalBytes)

		dashes[i] = arc - donutGap
		if dashes[i] < donutMinSlice {
			dashes[i] = donutMinSlice
		}
		if dashes[i] > dashes[widest] {
			widest = i
		}
	}

	// Widening a sliver to donutMinSlice buys visibility with room the ring
	// does not have, and the overshoot would wrap the last slice back over the
	// first. The widest slice gives the space back: it is the only one that can
	// lose a couple of units without becoming unreadable, and at six slices the
	// most that can be owed is donutSlices*(donutMinSlice+donutGap), far less
	// than the circumference.
	var needed float64
	for _, d := range dashes {
		needed += d + donutGap
	}
	if excess := needed - donutCircumference; excess > 0 {
		dashes[widest] = math.Max(donutMinSlice, dashes[widest]-excess)
	}

	var consumed float64
	for i := range slices {
		slices[i].Dash = trimFloat(dashes[i])
		slices[i].Gap = trimFloat(donutCircumference - dashes[i])
		// A dashoffset runs backwards around the circle, so the running total
		// is negated to lay slices out clockwise from twelve o'clock.
		slices[i].Offset = trimFloat(-consumed)

		// Advance by what is drawn: advancing by the smaller true arc would
		// start the next slice underneath a widened one, and the later colour
		// would win.
		consumed += dashes[i] + donutGap
	}
}

// trimFloat renders an SVG coordinate without trailing zeroes.
func trimFloat(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}
