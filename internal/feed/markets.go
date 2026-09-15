package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Markets — the handful of prices that move when the world does.
//
// Not a terminal. Seven gauges: the S&P 500 and the VIX for risk appetite,
// Brent for energy, gold and the dollar index for flight to safety, the US
// ten-year for rates, and Bitcoin. When a cable is cut or a strait closes, the
// question a reader has is "did anyone with money notice", and these are the
// numbers that answer it.
//
// Yahoo's chart endpoint is unofficial but has served this shape for a decade;
// it returns seven daily closes in under two seconds. CoinGecko is the one
// official API here, keyless at thirty calls a minute. Both are asked every
// fifteen minutes, which is generous for a strip that is read, not traded on.
const (
	yahooChartURL     = "https://query1.finance.yahoo.com/v8/finance/chart/%s?range=7d&interval=1d"
	coingeckoChartURL = "https://api.coingecko.com/api/v3/coins/%s/market_chart?vs_currency=usd&days=7&interval=daily"
)

var marketSymbols = []struct{ symbol, label, unit string }{
	{"^GSPC", "S&P 500", "pts"},
	{"^VIX", "VIX", "pts"},
	{"BZ=F", "Brent crude", "USD/bbl"},
	{"GC=F", "Gold", "USD/oz"},
	{"DX-Y.NYB", "US dollar index", "pts"},
	{"^TNX", "US 10-year yield", "%"},
}

var coinIDs = []struct{ id, label string }{
	{"bitcoin", "Bitcoin"},
}

type Markets struct {
	gaugeSet
	client *http.Client
}

func NewMarkets() *Markets {
	return &Markets{client: NewClient(45 * time.Second)}
}

func (m *Markets) Name() string { return "markets" }

func (m *Markets) Interval() time.Duration { return 15 * time.Minute }
func (m *Markets) Timeout() time.Duration  { return 2 * time.Minute }

// Fetch publishes gauges and returns no points: there is nowhere to put a
// stock index on a globe.
func (m *Markets) Fetch(ctx context.Context) ([]Point, error) {
	var (
		mu     sync.Mutex
		gauges []Gauge
		wg     sync.WaitGroup
		failed int
	)
	now := time.Now().UTC()

	for _, s := range marketSymbols {
		wg.Add(1)
		go func() {
			defer wg.Done()
			series, price, err := m.yahoo(ctx, s.symbol)
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				slog.Debug("markets: symbol failed", "symbol", s.symbol, "err", err)
				return
			}
			mu.Lock()
			gauges = append(gauges, Gauge{
				ID: "y-" + s.symbol, Label: s.label, Value: price, Unit: s.unit,
				Change: changePct(series), Series: series, At: now,
			})
			mu.Unlock()
		}()
	}
	for _, c := range coinIDs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			series, price, err := m.coingecko(ctx, c.id)
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				slog.Debug("markets: coin failed", "coin", c.id, "err", err)
				return
			}
			mu.Lock()
			gauges = append(gauges, Gauge{
				ID: "cg-" + c.id, Label: c.label, Value: price, Unit: "USD",
				Change: changePct(series), Series: series, At: now,
			})
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(gauges) == 0 {
		return nil, fmt.Errorf("markets: all %d sources failed", failed)
	}
	if failed > 0 {
		slog.Warn("markets: some gauges unavailable", "failed", failed, "ok", len(gauges))
	}
	m.publish(gauges)
	return []Point{}, nil
}

func (m *Markets) yahoo(ctx context.Context, symbol string) (map[string]float64, float64, error) {
	// A browser-ish agent: Yahoo answers 429 to anything that looks like a
	// script, and this project's own name alone counts as one.
	b, err := getBody(ctx, m.client, fmt.Sprintf(yahooChartURL, symbol),
		map[string]string{"User-Agent": "Mozilla/5.0 (compatible; " + userAgent + ")"})
	if err != nil {
		return nil, 0, err
	}
	var out struct {
		Chart struct {
			Result []struct {
				Meta struct {
					Price float64 `json:"regularMarketPrice"`
				} `json:"meta"`
				Timestamp  []int64 `json:"timestamp"`
				Indicators struct {
					Quote []struct {
						Close []*float64 `json:"close"`
					} `json:"quote"`
				} `json:"indicators"`
			} `json:"result"`
			Error *struct {
				Description string `json:"description"`
			} `json:"error"`
		} `json:"chart"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, 0, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if out.Chart.Error != nil {
		return nil, 0, fmt.Errorf("yahoo: %s", out.Chart.Error.Description)
	}
	if len(out.Chart.Result) == 0 || len(out.Chart.Result[0].Indicators.Quote) == 0 {
		return nil, 0, fmt.Errorf("yahoo: empty result")
	}
	r := out.Chart.Result[0]
	closes := r.Indicators.Quote[0].Close
	series := make(map[string]float64, len(r.Timestamp))
	for i, ts := range r.Timestamp {
		if i < len(closes) && closes[i] != nil {
			series[time.Unix(ts, 0).UTC().Format("01-02")] = round2(*closes[i])
		}
	}
	price := r.Meta.Price
	if price == 0 && len(closes) > 0 && closes[len(closes)-1] != nil {
		price = *closes[len(closes)-1]
	}
	return series, round2(price), nil
}

func (m *Markets) coingecko(ctx context.Context, id string) (map[string]float64, float64, error) {
	b, err := getBody(ctx, m.client, fmt.Sprintf(coingeckoChartURL, id), nil)
	if err != nil {
		return nil, 0, err
	}
	var out struct {
		Prices [][2]float64 `json:"prices"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, 0, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(out.Prices) == 0 {
		return nil, 0, fmt.Errorf("coingecko: no prices")
	}
	series := make(map[string]float64, len(out.Prices))
	for _, p := range out.Prices {
		series[time.UnixMilli(int64(p[0])).UTC().Format("01-02")] = round2(p[1])
	}
	last := out.Prices[len(out.Prices)-1][1]
	return series, round2(last), nil
}

func round2(v float64) float64 { return float64(int(v*100+0.5)) / 100 }
