package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

var errTMDBNotFound = errors.New("TMDB item not found")

type tmdbClient struct {
	baseURL string
	token   string
	client  *http.Client
}

type tmdbTitle struct {
	ID           int64  `json:"id"`
	Title        string `json:"title"`
	Name         string `json:"name"`
	ReleaseDate  string `json:"release_date"`
	FirstAirDate string `json:"first_air_date"`
	Overview     string `json:"overview"`
}

type mediaMatch struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Year     int    `json:"year"`
	Overview string `json:"overview,omitempty"`
}

func (item tmdbTitle) match(kind string) mediaMatch {
	title, date := item.Title, item.ReleaseDate
	if kind == "tv" {
		title, date = item.Name, item.FirstAirDate
	}
	var year int
	if len(date) >= 5 && date[4] == '-' {
		year, _ = strconv.Atoi(date[:4])
	}
	return mediaMatch{ID: item.ID, Title: title, Year: year, Overview: item.Overview}
}

func (c tmdbClient) search(ctx context.Context, kind, query string, year int) ([]mediaMatch, error) {
	params := url.Values{"query": {query}}
	if year != 0 {
		key := "primary_release_year"
		if kind == "tv" {
			key = "first_air_date_year"
		}
		params.Set(key, strconv.Itoa(year))
	}
	var response struct {
		Results []tmdbTitle `json:"results"`
	}
	if err := c.get(ctx, "/search/"+kind, params, &response); err != nil {
		return nil, err
	}
	matches := make([]mediaMatch, 0, 10)
	for _, result := range response.Results {
		match := result.match(kind)
		if match.ID > 0 && match.Title != "" && match.Year > 0 {
			matches = append(matches, match)
			if len(matches) == cap(matches) {
				break
			}
		}
	}
	return matches, nil
}

func (c tmdbClient) title(ctx context.Context, kind string, id int64) (mediaMatch, error) {
	var response tmdbTitle
	err := c.get(ctx, fmt.Sprintf("/%s/%d", kind, id), nil, &response)
	return response.match(kind), err
}

func (c tmdbClient) episode(ctx context.Context, id int64, season, episode int) (string, error) {
	var response struct {
		Name string `json:"name"`
	}
	err := c.get(ctx, fmt.Sprintf("/tv/%d/season/%d/episode/%d", id, season, episode), nil, &response)
	return response.Name, err
}

func (c tmdbClient) get(ctx context.Context, endpoint string, params url.Values, value any) error {
	if params == nil {
		params = make(url.Values)
	}
	params.Set("language", "en-US")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", "application/json")
	response, err := c.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound:
		return errTMDBNotFound
	case http.StatusOK:
		return json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(value)
	default:
		return fmt.Errorf("TMDB returned HTTP %d for %s", response.StatusCode, endpoint)
	}
}
