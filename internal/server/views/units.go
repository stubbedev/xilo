package views

import "strconv"

// Suffixes UnitInput adds to a field's name for its two halves.
const (
	SuffixValue = "_value"
	SuffixUnit  = "_unit"
)

// Unit is one choice of a number-and-unit input.
type Unit struct {
	Name     string
	Size     int64
	labelKey string
}

// Units from the largest down, the order they are tried in. A month is 30 days
// and a year 365.
var (
	DurationUnits = []Unit{
		{"y", 365 * 86400, "unit.years"},
		{"mo", 30 * 86400, "unit.months"},
		{"d", 86400, "unit.days"},
		{UnitHour, 3600, "unit.hours"},
	}
	SizeUnits = []Unit{
		{"TiB", 1 << 40, "unit.tib"},
		{"GiB", 1 << 30, "unit.gib"},
		{"MiB", 1 << 20, "unit.mib"},
	}
)

// UnitHour is what a duration without a unit is in; the defaults are what an
// empty input preselects.
const (
	UnitHour            = "h"
	DefaultDurationUnit = "d"
	DefaultSizeUnit     = "GiB"
)

// UnitSize is what the unit called name multiplies by, or fallback's size when
// there is none of that name.
func UnitSize(units []Unit, name, fallback string) int64 {
	var size int64
	for _, u := range units {
		if u.Name == name {
			return u.Size
		}
		if u.Name == fallback {
			size = u.Size
		}
	}
	return size
}

// splitUnits writes n in the largest unit that divides it. What fits none, which
// these inputs never submit, rounds down to the smallest.
func splitUnits(n int64, units []Unit, unset string) (value, unit string) {
	if n <= 0 {
		return "", unset
	}
	smallest := units[len(units)-1]
	for _, u := range units {
		if n%u.Size == 0 {
			return strconv.FormatInt(n/u.Size, 10), u.Name
		}
	}
	return strconv.FormatInt(n/smallest.Size, 10), smallest.Name
}

func durParts(secs int64) (value, unit string) {
	return splitUnits(secs, DurationUnits, DefaultDurationUnit)
}

func sizeParts(bytes int64) (value, unit string) {
	return splitUnits(bytes, SizeUnits, DefaultSizeUnit)
}
