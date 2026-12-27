package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

var weatherHTTPClient = &http.Client{Timeout: 8 * time.Second}

func getCurrentTime() string {
	now := time.Now()
	zone, offset := now.Zone()
	return fmt.Sprintf(
		"local_time=%s weekday=%s timezone=%s (UTC%+d) unix=%d",
		now.Format("2006-01-02 15:04:05"), now.Weekday().String(), zone, offset/3600, now.Unix(),
	)
}

func fetchWeather(ctx context.Context, city string) (string, error) {
	city = strings.TrimSpace(city)
	if city == "" {
		city = strings.TrimSpace(os.Getenv("TARS_DEFAULT_CITY"))
	}
	if city != "" {
		if out, err := fetchOpenMeteo(ctx, city); err == nil {
			return out, nil
		}
	}
	return fetchWttr(ctx, city)
}

func fetchOpenMeteo(ctx context.Context, city string) (string, error) {
	geoURL := "https://geocoding-api.open-meteo.com/v1/search?count=1&language=zh&name=" + url.QueryEscape(city)
	body, err := httpGetBody(ctx, geoURL)
	if err != nil {
		return "", err
	}
	var geo struct {
		Results []struct {
			Name      string  `json:"name"`
			Country   string  `json:"country"`
			Admin1    string  `json:"admin1"`
			Latitude  float64 `json:"latitude"`
			Longitude float64 `json:"longitude"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &geo); err != nil || len(geo.Results) == 0 {
		return "", fmt.Errorf("city %q not found", city)
	}
	loc := geo.Results[0]

	fcURL := fmt.Sprintf(
		"https://api.open-meteo.com/v1/forecast?latitude=%.4f&longitude=%.4f&current=temperature_2m,apparent_temperature,relative_humidity_2m,weather_code,wind_speed_10m&daily=temperature_2m_max,temperature_2m_min,precipitation_probability_max&forecast_days=2&timezone=auto",
		loc.Latitude, loc.Longitude,
	)
	fcBody, err := httpGetBody(ctx, fcURL)
	if err != nil {
		return "", err
	}
	var fc struct {
		Current struct {
			Temperature float64 `json:"temperature_2m"`
			FeelsLike   float64 `json:"apparent_temperature"`
			Humidity    int     `json:"relative_humidity_2m"`
			WeatherCode int     `json:"weather_code"`
			WindSpeed   float64 `json:"wind_speed_10m"`
		} `json:"current"`
		Daily struct {
			TempMax    []float64 `json:"temperature_2m_max"`
			TempMin    []float64 `json:"temperature_2m_min"`
			RainChance []int     `json:"precipitation_probability_max"`
		} `json:"daily"`
	}
	if err := json.Unmarshal(fcBody, &fc); err != nil {
		return "", err
	}

	place := loc.Name
	if loc.Admin1 != "" && loc.Admin1 != loc.Name {
		place += ", " + loc.Admin1
	}
	if loc.Country != "" {
		place += ", " + loc.Country
	}
	summary := fmt.Sprintf(
		"Location: %s | Now: %s, %.1f°C (feels %.1f°C), humidity %d%%, wind %.1f km/h",
		place, describeWMO(fc.Current.WeatherCode),
		fc.Current.Temperature, fc.Current.FeelsLike, fc.Current.Humidity, fc.Current.WindSpeed,
	)
	if len(fc.Daily.TempMin) > 0 && len(fc.Daily.TempMax) > 0 {
		rain := 0
		if len(fc.Daily.RainChance) > 0 {
			rain = fc.Daily.RainChance[0]
		}
		summary += fmt.Sprintf(" | Today: %.1f~%.1f°C, rain %d%%", fc.Daily.TempMin[0], fc.Daily.TempMax[0], rain)
	}
	return summary, nil
}

func fetchWttr(ctx context.Context, city string) (string, error) {
	endpoint := "https://wttr.in/" + url.PathEscape(city) + "?format=j1"
	body, err := httpGetBody(ctx, endpoint)
	if err != nil {
		return "", err
	}
	var w struct {
		CurrentCondition []struct {
			TempC       string `json:"temp_C"`
			FeelsLikeC  string `json:"FeelsLikeC"`
			Humidity    string `json:"humidity"`
			WindKmph    string `json:"windspeedKmph"`
			WeatherDesc []struct {
				Value string `json:"value"`
			} `json:"weatherDesc"`
		} `json:"current_condition"`
		NearestArea []struct {
			AreaName []struct {
				Value string `json:"value"`
			} `json:"areaName"`
			Region []struct {
				Value string `json:"value"`
			} `json:"region"`
			Country []struct {
				Value string `json:"value"`
			} `json:"country"`
		} `json:"nearest_area"`
		Weather []struct {
			MinTempC string `json:"mintempC"`
			MaxTempC string `json:"maxtempC"`
		} `json:"weather"`
	}
	if err := json.Unmarshal(body, &w); err != nil || len(w.CurrentCondition) == 0 {
		return "", fmt.Errorf("weather response unavailable")
	}
	cur := w.CurrentCondition[0]
	desc := "unknown"
	if len(cur.WeatherDesc) > 0 {
		desc = cur.WeatherDesc[0].Value
	}
	place := city
	if place == "" && len(w.NearestArea) > 0 && len(w.NearestArea[0].AreaName) > 0 {
		place = w.NearestArea[0].AreaName[0].Value
		if len(w.NearestArea[0].Country) > 0 {
			place += ", " + w.NearestArea[0].Country[0].Value
		}
	}
	out := fmt.Sprintf(
		"Location: %s | Now: %s, %s°C (feels %s°C), humidity %s%%, wind %s km/h",
		place, desc, cur.TempC, cur.FeelsLikeC, cur.Humidity, cur.WindKmph,
	)
	if len(w.Weather) > 0 {
		out += fmt.Sprintf(" | Today: %s~%s°C", w.Weather[0].MinTempC, w.Weather[0].MaxTempC)
	}
	return out, nil
}

func httpGetBody(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "tars/0.1")
	resp, err := weatherHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("http %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 512<<10))
}

func describeWMO(code int) string {
	switch {
	case code == 0:
		return "晴 / Clear"
	case code <= 3:
		return "多云 / Partly cloudy"
	case code == 45 || code == 48:
		return "雾 / Fog"
	case code >= 51 && code <= 57:
		return "毛毛雨 / Drizzle"
	case code >= 61 && code <= 67:
		return "雨 / Rain"
	case code >= 71 && code <= 77:
		return "雪 / Snow"
	case code >= 80 && code <= 82:
		return "阵雨 / Showers"
	case code >= 95:
		return "雷暴 / Thunderstorm"
	default:
		return fmt.Sprintf("WMO(%d)", code)
	}
}
