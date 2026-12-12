package main

// Tag "shape" matching: a candidate tag is only comparable to the running tag
// when it has the same prefix, the same number of numeric parts, and the same
// suffix with digits masked. So 1.27.0-alpine only ever moves to x.y.z-alpine,
// v2.3 only to vX.Y, and "latest" has no version at all (digest tracking only).

import (
	"regexp"
	"strconv"
	"strings"
)

type Level int

const (
	LevelNone Level = iota
	LevelDigest
	LevelPatch
	LevelMinor
	LevelMajor
)

func (l Level) String() string {
	return [...]string{"none", "digest", "patch", "minor", "major"}[l]
}

func parseLevel(s string) (Level, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none", "off":
		return LevelNone, true
	case "digest":
		return LevelDigest, true
	case "patch":
		return LevelPatch, true
	case "minor":
		return LevelMinor, true
	case "major", "all":
		return LevelMajor, true
	}
	return LevelNone, false
}

type Version struct {
	Raw        string
	Prefix     string
	Nums       []int
	Suffix     string // digits masked as #
	SuffixNums []int
}

var (
	verRe   = regexp.MustCompile(`^([A-Za-z_-]*?)(\d+(?:\.\d+)*)(.*)$`)
	digitRe = regexp.MustCompile(`\d+`)
)

func ParseVersion(tag string) (Version, bool) {
	m := verRe.FindStringSubmatch(tag)
	if m == nil {
		return Version{}, false
	}
	v := Version{Raw: tag, Prefix: m[1], Suffix: digitRe.ReplaceAllString(m[3], "#")}
	for _, p := range strings.Split(m[2], ".") {
		n, err := strconv.Atoi(p)
		if err != nil || len(p) > 9 {
			return Version{}, false // giant numbers are build ids / dates-as-ints, not versions
		}
		v.Nums = append(v.Nums, n)
	}
	for _, p := range digitRe.FindAllString(m[3], -1) {
		n, _ := strconv.Atoi(p)
		v.SuffixNums = append(v.SuffixNums, n)
	}
	// A bare commit-ish like "8f3a2c1" or a date stamp like 20241201 is not a version.
	if len(v.Nums) == 1 && v.Nums[0] > 100000 {
		return Version{}, false
	}
	return v, true
}

func (a Version) SameShape(b Version) bool {
	return a.Prefix == b.Prefix && len(a.Nums) == len(b.Nums) && a.Suffix == b.Suffix
}

// Compare returns -1, 0, 1. Only meaningful for SameShape versions.
func (a Version) Compare(b Version) int {
	for i := range a.Nums {
		if a.Nums[i] != b.Nums[i] {
			if a.Nums[i] < b.Nums[i] {
				return -1
			}
			return 1
		}
	}
	for i := range a.SuffixNums {
		if i >= len(b.SuffixNums) {
			return 1
		}
		if a.SuffixNums[i] != b.SuffixNums[i] {
			if a.SuffixNums[i] < b.SuffixNums[i] {
				return -1
			}
			return 1
		}
	}
	if len(a.SuffixNums) < len(b.SuffixNums) {
		return -1
	}
	return 0
}

// BumpLevel classifies the jump from a to b (b > a).
func BumpLevel(a, b Version) Level {
	for i := range a.Nums {
		if a.Nums[i] != b.Nums[i] {
			switch i {
			case 0:
				return LevelMajor
			case 1:
				return LevelMinor
			default:
				return LevelPatch
			}
		}
	}
	return LevelPatch // only the suffix build number moved (e.g. -ls45 -> -ls46)
}

// Candidates picks, from tags, the newest version of each level above cur.
// best[LevelPatch] is the newest tag that is only a patch bump, and so on.
func Candidates(cur Version, tags []string, pattern *regexp.Regexp) map[Level]Version {
	best := map[Level]Version{}
	for _, t := range tags {
		if pattern != nil && !pattern.MatchString(t) {
			continue
		}
		v, ok := ParseVersion(t)
		if !ok || !v.SameShape(cur) || v.Compare(cur) <= 0 {
			continue
		}
		lvl := BumpLevel(cur, v)
		if old, ok := best[lvl]; !ok || v.Compare(old) > 0 {
			best[lvl] = v
		}
	}
	return best
}

// NewestWithin returns the newest candidate whose level is <= max.
func NewestWithin(best map[Level]Version, max Level) (Version, Level, bool) {
	for l := max; l >= LevelPatch; l-- {
		if v, ok := best[l]; ok {
			return v, l, true
		}
	}
	return Version{}, LevelNone, false
}
