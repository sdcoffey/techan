package example

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sdcoffey/big"
	"github.com/sdcoffey/techan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Seven invented daily values. They end on 2026-03-08, the day before yesterday
// for a strategy running on 2026-03-10. One day is null.
const moodResponse = `{"success":true,"data":{"asset":{"class":"crypto","identifier":"bitcoin","name":"Bitcoin"},
"kind":"index","unit":"index points","days":7,"series":[
{"date":"2026-03-02","value":61},
{"date":"2026-03-03","value":22},
{"date":"2026-03-04","value":null},
{"date":"2026-03-05","value":30},
{"date":"2026-03-06","value":55},
{"date":"2026-03-07","value":48},
{"date":"2026-03-08","value":18}]},"meta":null}`

func dailySeries(first time.Time, candles int) *techan.TimeSeries {
	series := techan.NewTimeSeries()
	for i := 0; i < candles; i++ {
		candle := techan.NewCandle(techan.NewTimePeriod(first.AddDate(0, 0, i), 24*time.Hour))
		candle.ClosePrice = big.NewDecimal(float64(100 + i))
		series.AddCandle(candle)
	}
	return series
}

func moodServer(t *testing.T, status int, body string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v2/get_chart_data", r.URL.Path)
		assert.Equal(t, "class=crypto&days=7&identifier=bitcoin&kind=index", r.URL.RawQuery)
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func fetchTestMood(t *testing.T, status int, body string) (Mood, error) {
	server := moodServer(t, status, body)
	return FetchMood(server.Client(), server.URL, "test-key", "crypto", "bitcoin")
}

func TestFetchMoodSkipsNullDays(t *testing.T) {
	mood, err := fetchTestMood(t, http.StatusOK, moodResponse)

	require.NoError(t, err)
	assert.Len(t, mood, 6)
	assert.Equal(t, 22.0, mood["2026-03-03"])
	_, found := mood["2026-03-04"]
	assert.False(t, found)
}

func TestFetchMoodReportsAPIError(t *testing.T) {
	_, err := fetchTestMood(t, http.StatusUnauthorized,
		`{"success":false,"error":{"code":"unauthorized","message":"Invalid API key."}}`)

	assert.EqualError(t, err, "assetfeed: the key was rejected, check ASSETFEED_API_KEY")
}

func TestFetchMoodRejectsUnreadableBody(t *testing.T) {
	_, err := fetchTestMood(t, http.StatusBadGateway, "<html>bad gateway</html>")

	assert.ErrorContains(t, err, "assetfeed: HTTP 502")
}

func TestFetchMoodNeedsAKey(t *testing.T) {
	_, err := FetchMood(http.DefaultClient, "http://unused.invalid", "", "crypto", "bitcoin")

	assert.ErrorContains(t, err, "ASSETFEED_API_KEY")
}

func TestMoodRuleUsesTheLatestEarlierReading(t *testing.T) {
	mood, err := fetchTestMood(t, http.StatusOK, moodResponse)
	require.NoError(t, err)

	first := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	rule := NewMoodRule(dailySeries(first, 13), mood, 30)

	expected := []bool{
		true,  // 03-02: no earlier reading
		true,  // 03-03: 61 from 03-02; its own 22 is not known yet
		false, // 03-04: 22
		false, // 03-05: 03-04 is null, so 22 from 03-03 still counts
		true,  // 03-06: 30 is not below the minimum
		true,  // 03-07: 55
		true,  // 03-08: 48
		false, // 03-09: 18
		false, // 03-10: 18, the day before yesterday
		false, // 03-11: 18, three days old
		true,  // 03-12: too old, the rule stops blocking
		true,  // 03-13
		true,  // 03-14
	}
	for index, want := range expected {
		assert.Equal(t, want, rule.IsSatisfied(index, nil), "index %d", index)
	}
}

func TestMoodRuleIgnoresTrailingNull(t *testing.T) {
	mood, err := fetchTestMood(t, http.StatusOK, `{"success":true,"data":{"series":[
		{"date":"2026-03-07","value":70},{"date":"2026-03-08","value":null}]}}`)
	require.NoError(t, err)

	series := dailySeries(time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC), 1)

	assert.True(t, NewMoodRule(series, mood, 30).IsSatisfied(0, nil))
}

func TestMoodRuleBlocksAStrategyEntry(t *testing.T) {
	series := dailySeries(time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC), 1)
	price := techan.OverIndicatorRule{
		First:  techan.NewClosePriceIndicator(series),
		Second: techan.NewConstantIndicator(50),
	}
	record := techan.NewTradingRecord()

	bearish := techan.RuleStrategy{EntryRule: techan.And(price, NewMoodRule(series, Mood{"2026-03-08": 18}, 30))}
	calm := techan.RuleStrategy{EntryRule: techan.And(price, NewMoodRule(series, Mood{"2026-03-08": 64}, 30))}

	assert.False(t, bearish.ShouldEnter(0, record))
	assert.True(t, calm.ShouldEnter(0, record))
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMoodStrategyExample(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	t.Setenv("ASSETFEED_API_KEY", "test-key")

	// Falling prices and then a breakout on 2026-03-10, after ten days of history.
	series := techan.NewTimeSeries()
	for i := 0; i < 11; i++ {
		day := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i)
		candle := techan.NewCandle(techan.NewTimePeriod(day, 24*time.Hour))
		candle.ClosePrice = big.NewDecimal(float64(100 - i))
		if i == 10 {
			candle.ClosePrice = big.NewDecimal(120)
		}
		series.AddCandle(candle)
	}

	for value, want := range map[string]bool{"18": false, "64": true, "null": true} {
		body := `{"success":true,"data":{"series":[{"date":"2026-03-08","value":` + value + `}]}}`
		http.DefaultTransport = roundTripper(func(r *http.Request) (*http.Response, error) {
			assert.Equal(t, "api.assetfeed.com", r.URL.Host)
			response := httptest.NewRecorder()
			_, _ = response.WriteString(body)
			return response.Result(), nil
		})

		strategy, err := MoodStrategyExample(series)

		require.NoError(t, err)
		assert.Equal(t, want, strategy.ShouldEnter(10, techan.NewTradingRecord()), "mood %s", value)
	}
}

func TestFetchMoodExplainsKeyAndLimitErrors(t *testing.T) {
	for status, message := range map[int]string{
		http.StatusForbidden:       "assetfeed: the key does not allow 7 days of history, lower ASSETFEED_DAYS",
		http.StatusPaymentRequired: "assetfeed: the request limit of the key is reached",
		http.StatusTooManyRequests: "assetfeed: the request limit of the key is reached",
	} {
		_, err := fetchTestMood(t, status, `{"success":false}`)

		assert.EqualError(t, err, message)
	}
}

func TestFetchMoodDaysSetting(t *testing.T) {
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Get("days")
		_, _ = w.Write([]byte(moodResponse))
	}))
	t.Cleanup(server.Close)

	t.Setenv("ASSETFEED_DAYS", "30")
	_, err := FetchMood(server.Client(), server.URL, "test-key", "crypto", "bitcoin")
	require.NoError(t, err)
	assert.Equal(t, "30", query)

	query = ""
	t.Setenv("ASSETFEED_DAYS", "10")
	_, err = FetchMood(server.Client(), server.URL, "test-key", "crypto", "bitcoin")
	assert.ErrorContains(t, err, "ASSETFEED_DAYS must be one of 3, 7, 14")
	assert.Empty(t, query)
}
