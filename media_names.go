package main

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type mediaGuess struct {
	Kind    string `json:"kind"`
	Query   string `json:"query"`
	Year    int    `json:"year,omitempty"`
	Season  *int   `json:"season,omitempty"`
	Episode int    `json:"episode,omitempty"`
}

var (
	tvMarker = regexp.MustCompile(`(?i)\b(?:s(\d{1,3})[ ._-]*e(\d{1,3})|(\d{1,3})x(\d{1,3}))(?:\b|e)`)
	tvRange  = regexp.MustCompile(`(?i)^(?:e\d|[ ._]*-[ ._]*(?:e\d|\d{1,3}(?:\b|e))|[ ._]+e\d)`)
	yearTag  = regexp.MustCompile(`\b(18\d{2}|19\d{2}|20\d{2}|21\d{2})\b`)
	videoTag = regexp.MustCompile(`(?i)\b(?:480[pi]|720[pi]|1080[pi]|2160[pi]|4320p|4k|uhd|hdr10|bluray|blu ray|bdrip|brrip|webrip|web rip|web dl|hdtv|dvdrip|x26[45]|h26[45]|hevc|remux)\b`)
)

func isVideo(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mkv", ".mp4", ".m4v", ".avi", ".mov", ".wmv", ".webm", ".mpg", ".mpeg", ".ts", ".m2ts":
		return true
	default:
		return false
	}
}

func guessMedia(name string) *mediaGuess {
	if !isVideo(name) {
		return nil
	}
	base := strings.TrimSuffix(path.Base(name), path.Ext(name))
	base = strings.NewReplacer(".", " ", "_", " ").Replace(base)
	guess := &mediaGuess{Kind: "movie"}
	if start, end := tvEpisodeMarker(base); start >= 0 {
		parts := tvMarker.FindStringSubmatch(base[start:])
		guess.Kind = "tv"
		if !tvRange.MatchString(base[end:]) && !strings.HasSuffix(strings.ToLower(parts[0]), "e") &&
			!tvMarker.MatchString(base[end:]) {
			season, episode := parts[1]+parts[3], parts[2]+parts[4]
			number, _ := strconv.Atoi(season)
			guess.Season = &number
			guess.Episode, _ = strconv.Atoi(episode)
		}
		base = base[:start]
		if strings.TrimSpace(base) == "" && path.Dir(name) != "." {
			dir := path.Dir(name)
			base = path.Base(dir)
			if strings.HasPrefix(strings.ToLower(base), "season ") && path.Dir(dir) != "." {
				base = path.Base(path.Dir(dir))
			}
			base = strings.NewReplacer(".", " ", "_", " ").Replace(base)
		}
	}
	if index := videoTag.FindStringIndex(base); index != nil && index[0] > 0 {
		base = base[:index[0]]
	}
	if years := yearTag.FindAllStringSubmatchIndex(base, -1); len(years) > 0 {
		last := years[len(years)-1]
		// A leading year may be the title (1917, 1883), not its release date.
		if title := strings.Trim(base[:last[0]], " -(["); title != "" {
			guess.Year, _ = strconv.Atoi(base[last[2]:last[3]])
			base = title
		}
	}
	guess.Query = strings.Join(strings.Fields(strings.Trim(base, " -([])")), " ")
	return guess
}

func tvEpisodeMarker(base string) (int, int) {
	marker := tvMarker.FindStringIndex(base)
	if marker == nil {
		return -1, -1
	}
	return marker[0], marker[1]
}

func mediaDestination(kind string, match mediaMatch, season, episode int, episodeTitle, source string) string {
	title := portableSegment(match.Title, 140)
	if title == "" || match.Year < 1 || match.Year > 9999 {
		return ""
	}
	label := fmt.Sprintf("%s (%04d)", title, match.Year)
	filename := label
	folder := label
	if kind == "tv" {
		folder = path.Join(label, fmt.Sprintf("Season %02d", season))
		filename += fmt.Sprintf(" - S%02dE%02d", season, episode)
		if episodeName := portableSegment(episodeTitle, 80); episodeName != "" {
			filename += " - " + episodeName
		}
	}
	return path.Join(folder, filename+path.Ext(source))
}

func portableSegment(value string, maxBytes int) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return ' '
		}
		return r
	}, value)
	value = strings.Trim(strings.Join(strings.Fields(value), " "), " .")
	if len(value) > maxBytes {
		for !utf8.RuneStart(value[maxBytes]) {
			maxBytes--
		}
		value = strings.TrimRight(value[:maxBytes], " .")
	}
	return value
}
