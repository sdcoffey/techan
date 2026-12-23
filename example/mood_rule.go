package example

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/sdcoffey/techan"
)

// This file is an example of a custom Rule that reads data from outside the
// TimeSeries. The data is the daily AssetFeed Sentiment Index of one asset, from
// 0 (very bearish) to 100 (very bullish):
// https://assetfeed.com/market-data/api?utm_source=github&utm_medium=pr&utm_campaign=integrations&utm_content=techan
//
// It is an example and not a trading signal.
// It reads 7 days; the ASSETFEED_DAYS environment variable changes that.

const (
	moodURL        = "https://api.assetfeed.com"
	moodDateLayout = "2006-01-02"
	// Readings can arrive two days late. Older than this, a reading is ignored.
	moodMaxAgeDays = 3
)

// Mood maps a UTC date (YYYY-MM-DD) to the index value of that day.
// Days without a value are left out.
type Mood map[string]float64

// FetchMood loads the last 7 days (or ASSETFEED_DAYS) of the index for one asset. The class is
// crypto, stock, etf, forex or commodity, and the identifier is, for example,
// bitcoin, AAPL or EUR-USD.
func FetchMood(client *http.Client, baseURL, apiKey, class, identifier string) (Mood, error) {
	if apiKey == "" {
		return nil, errors.New("assetfeed: set the ASSETFEED_API_KEY environment variable")
	}

	days := os.Getenv("ASSETFEED_DAYS")
	switch days {
	case "":
		days = "7"
	case "3", "7", "14", "30", "90", "180", "365":
	default:
		return nil, errors.New("assetfeed: ASSETFEED_DAYS must be one of 3, 7, 14, 30, 90, 180, 365")
	}

	query := url.Values{"class": {class}, "identifier": {identifier}, "kind": {"index"}, "days": {days}}
	request, err := http.NewRequest(http.MethodGet, baseURL+"/api/v2/get_chart_data?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)

	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	switch response.StatusCode {
	case http.StatusUnauthorized:
		return nil, errors.New("assetfeed: the key was rejected, check ASSETFEED_API_KEY")
	case http.StatusForbidden:
		return nil, fmt.Errorf("assetfeed: the key does not allow %s days of history, lower ASSETFEED_DAYS", days)
	case http.StatusPaymentRequired, http.StatusTooManyRequests:
		return nil, errors.New("assetfeed: the request limit of the key is reached")
	}

	var payload struct {
		Success bool `json:"success"`
		Data    struct {
			Series []struct {
				Date  string   `json:"date"`
				Value *float64 `json:"value"`
			} `json:"series"`
		} `json:"data"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("assetfeed: HTTP %d: %w", response.StatusCode, err)
	}
	if response.StatusCode != http.StatusOK || !payload.Success {
		return nil, fmt.Errorf("assetfeed: HTTP %d: %s", response.StatusCode, payload.Error.Message)
	}

	mood := Mood{}
	for _, point := range payload.Data.Series {
		// null means too few posts to tell. It is not a zero.
		if point.Value != nil {
			mood[point.Date] = *point.Value
		}
	}
	return mood, nil
}

type moodRule struct {
	series  *techan.TimeSeries
	mood    Mood
	minimum float64
}

// NewMoodRule returns a Rule to be combined with an entry rule using techan.And.
// It is not satisfied when the latest reading dated before the day of the candle
// is below minimum. Without a reading from the previous 3 days it is satisfied,
// so it never blocks on missing data. A week of readings only reaches recent
// candles; on older history the rule changes nothing.
func NewMoodRule(series *techan.TimeSeries, mood Mood, minimum float64) techan.Rule {
	return moodRule{series: series, mood: mood, minimum: minimum}
}

func (rule moodRule) IsSatisfied(index int, _ *techan.TradingRecord) bool {
	day := rule.series.Candles[index].Period.Start.UTC()

	// Start at the previous day: the value of the candle's own day is not
	// known while that day is still being traded.
	for age := 1; age <= moodMaxAgeDays; age++ {
		if value, ok := rule.mood[day.AddDate(0, 0, -age).Format(moodDateLayout)]; ok {
			return value >= rule.minimum
		}
	}
	return true
}

// MoodStrategyExample buys when the price crosses above its 10 day average,
// unless the mood around bitcoin is below 30. The threshold is a choice made
// for this example. Pass your own daily candles.
func MoodStrategyExample(series *techan.TimeSeries) (techan.Strategy, error) {
	mood, err := FetchMood(&http.Client{Timeout: 10 * time.Second}, moodURL,
		os.Getenv("ASSETFEED_API_KEY"), "crypto", "bitcoin")
	if err != nil {
		return nil, err
	}

	price := techan.NewClosePriceIndicator(series)
	average := techan.NewSimpleMovingAverage(price, 10)

	return techan.RuleStrategy{
		UnstablePeriod: 10,
		EntryRule: techan.And(
			techan.And(techan.NewCrossUpIndicatorRule(average, price), techan.PositionNewRule{}),
			NewMoodRule(series, mood, 30)),
		ExitRule: techan.And(
			techan.NewCrossDownIndicatorRule(price, average),
			techan.PositionOpenRule{}),
	}, nil
}
