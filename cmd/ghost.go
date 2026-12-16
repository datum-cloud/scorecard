package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var ghostRevenueCmd = &cobra.Command{
	Use:   "ghost-revenue",
	Short: "Metered usage priced at the public price list, per week",
	Long: `Usage Ghost Revenue: what each week's metered usage would bill at the public
price list, before its discounts. Billing is not switched on for usage, so
this is the revenue the platform would be earning.

Usage comes from UsageQuery (usage.billing.miloapis.com) on the platform, for
every billing account, 50 accounts per query, as daily points per project.
Each project's usage is attributed to the billing account it is bound to.

Prices come from a PriceList (--price-list, default "public"). Production has
no usage prices yet, so --prices-session can read the list from another
environment, such as staging. Usage is converted to each price's unit and
priced the way an invoice would: per billing account and calendar month, so
free allowances and tiers (egress) carry on from earlier in the month.

Usage with no price (a meter, unit or dimension value the list does not
price) is not counted and is listed on stderr.

Both sessions need staff access: pass them as email@api-host, for example
--session you@datum.net@api.datum.net. The scorecard target is +10% week over
week.`,
	RunE: runGhostRevenue,
}

func init() {
	platformCmd.AddCommand(ghostRevenueCmd)
	addGhostFlags(ghostRevenueCmd)
}

func addGhostFlags(c *cobra.Command) {
	c.Flags().String("session", "", "datumctl session for usage (email@api-host); defaults to DATUM_SESSION or the active session")
	c.Flags().String("prices-session", "", "datumctl session to read the price list from; defaults to --session")
	c.Flags().String("price-list", "public", "Name of the PriceList to price usage with")
}

// --- datumctl --------------------------------------------------------------------------

func datumctlArgs(session string, args ...string) []string {
	if session != "" {
		args = append(args, "--session", session)
	}
	return args
}

func runDatumctl(ctx context.Context, datumctl string, stdin []byte, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, datumctl, args...)
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		lower := strings.ToLower(msg)
		switch {
		case strings.Contains(lower, "keyring") || strings.Contains(lower, "oauth2") || strings.Contains(lower, "credentials"):
			return nil, fmt.Errorf("authentication error: run 'datumctl login' for that account and try again: %s", msg)
		case strings.Contains(lower, "forbidden"):
			return nil, fmt.Errorf("permission denied: platform-wide billing needs a staff session (--session): %s", msg)
		}
		return nil, fmt.Errorf("datumctl %s: %v: %s", strings.Join(args, " "), err, msg)
	}
	return out, nil
}

// --- price list ------------------------------------------------------------------------

type priceTier struct {
	From  float64
	UpTo  float64 // +Inf for the last tier
	Price float64
}

type priceRate struct {
	MatchValue string // "" for the catch-all rate
	Flat       float64
	Tiers      []priceTier // set for tiered rates, instead of Flat
}

type meterPrice struct {
	Item      string // price list item name, e.g. "alb-egress"
	Unit      string // pricing unit, e.g. "GB"
	Dimension string // dimension the rates depend on, "" if none
	Rates     []priceRate
}

// rateFor picks the rate for a dimension value: the matching rate, else the
// catch-all.
func (p meterPrice) rateFor(value string) (priceRate, int, bool) {
	catchAll := -1
	for i, r := range p.Rates {
		if r.MatchValue == "" {
			catchAll = i
		} else if p.Dimension != "" && r.MatchValue == value {
			return r, i, true
		}
	}
	if catchAll >= 0 {
		return p.Rates[catchAll], catchAll, true
	}
	return priceRate{}, 0, false
}

func parseDecimal(s string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(s), 64)
}

// loadPriceList returns the usage prices of a PriceList, keyed by meter name
// (e.g. "networking.datumapis.com/gateway/egress-bytes").
func loadPriceList(ctx context.Context, datumctl, session, name string) (map[string]meterPrice, error) {
	out, err := runDatumctl(ctx, datumctl, nil,
		datumctlArgs(session, "get", "pricelist", name, "--platform-wide", "-o", "json")...)
	if err != nil {
		return nil, fmt.Errorf("reading price list %q: %w", name, err)
	}
	var pl struct {
		Status struct {
			Sections []struct {
				Items []struct {
					Name  string `json:"name"`
					Price *struct {
						ChargeType  string `json:"chargeType"`
						Currency    string `json:"currency"`
						Metric      string `json:"metric"`
						PricingUnit string `json:"pricingUnit"`
						Rates       []struct {
							Flat  string `json:"flat"`
							Match *struct {
								Dimension string `json:"dimension"`
								Value     string `json:"value"`
							} `json:"match"`
							Tiers []struct {
								From string `json:"from"`
								UpTo string `json:"upTo"`
								Rate string `json:"rate"`
							} `json:"tiers"`
						} `json:"rates"`
					} `json:"price"`
				} `json:"items"`
			} `json:"sections"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &pl); err != nil {
		return nil, fmt.Errorf("parsing price list %q: %w", name, err)
	}

	prices := map[string]meterPrice{}
	for _, s := range pl.Status.Sections {
		for _, it := range s.Items {
			p := it.Price
			if p == nil || p.ChargeType != "Usage" || p.Metric == "" {
				continue
			}
			if p.Currency != "USD" {
				return nil, fmt.Errorf("price list item %s is in %s; only USD is supported", it.Name, p.Currency)
			}
			mp := meterPrice{Item: it.Name, Unit: p.PricingUnit}
			for _, r := range p.Rates {
				var rate priceRate
				if r.Match != nil {
					if mp.Dimension != "" && mp.Dimension != r.Match.Dimension {
						return nil, fmt.Errorf("price list item %s has rates on two dimensions", it.Name)
					}
					mp.Dimension = r.Match.Dimension
					rate.MatchValue = r.Match.Value
				}
				if len(r.Tiers) > 0 {
					for _, t := range r.Tiers {
						tier := priceTier{UpTo: math.Inf(1)}
						var err error
						if tier.From, err = parseDecimal(t.From); err != nil {
							return nil, fmt.Errorf("%s: tier from %q: %w", it.Name, t.From, err)
						}
						if t.UpTo != "" {
							if tier.UpTo, err = parseDecimal(t.UpTo); err != nil {
								return nil, fmt.Errorf("%s: tier upTo %q: %w", it.Name, t.UpTo, err)
							}
						}
						if tier.Price, err = parseDecimal(t.Rate); err != nil {
							return nil, fmt.Errorf("%s: tier rate %q: %w", it.Name, t.Rate, err)
						}
						rate.Tiers = append(rate.Tiers, tier)
					}
				} else {
					f, err := parseDecimal(r.Flat)
					if err != nil {
						return nil, fmt.Errorf("%s: rate %q: %w", it.Name, r.Flat, err)
					}
					rate.Flat = f
				}
				mp.Rates = append(mp.Rates, rate)
			}
			prices[p.Metric] = mp
		}
	}
	if len(prices) == 0 {
		return nil, fmt.Errorf("price list %q has no usage prices", name)
	}
	return prices, nil
}

// unitFactor converts a meter's unit (UCUM, as MeterDefinitions declare
// them) to a pricing unit. Decimal data units, as the price tables count
// them: a GB is 10^9 bytes, a GiB 2^30.
func unitFactor(meterUnit, pricingUnit string) (float64, bool) {
	type conv struct{ from, to string }
	factors := map[conv]float64{
		{"By", "GB"}:                     1e-9,
		{"By", "GiB"}:                    1.0 / (1 << 30),
		{"By", "TB"}:                     1e-12,
		{"By.s", "gib-second"}:           1.0 / (1 << 30),
		{"By.s", "gib-hour"}:             1.0 / (1 << 30) / 3600,
		{"{millicore}.s", "vcpu-second"}: 1e-3,
		{"{millicore}.s", "vcpu-hour"}:   1e-3 / 3600,
		{"s", "ip-hour"}:                 1.0 / 3600,
		{"s", "hour"}:                    1.0 / 3600,
		{"s", "second"}:                  1,
		{"{request}", "request"}:         1,
		{"{token}", "token"}:             1,
		{"{message}", "message"}:         1,
	}
	f, ok := factors[conv{meterUnit, pricingUnit}]
	return f, ok
}

// tieredSplit splits usage from `used` to `used+qty`, within a month's
// cumulative tiers, into the quantity that falls in each tier.
func tieredSplit(tiers []priceTier, used, qty float64) []float64 {
	split := make([]float64, len(tiers))
	lo, hi := used, used+qty
	for i, t := range tiers {
		a, b := math.Max(lo, t.From), math.Min(hi, t.UpTo)
		if b > a {
			split[i] = b - a
		}
	}
	return split
}

// tieredAmount is what usage from `used` to `used+qty` costs.
func tieredAmount(tiers []priceTier, used, qty float64) float64 {
	amount := 0.0
	for i, q := range tieredSplit(tiers, used, qty) {
		amount += q * tiers[i].Price
	}
	return amount
}

// --- usage -------------------------------------------------------------------------------

type billingAccountRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func listBillingAccounts(ctx context.Context, datumctl, session string) ([]billingAccountRef, error) {
	out, err := runDatumctl(ctx, datumctl, nil,
		datumctlArgs(session, "get", "billingaccounts", "-A", "--platform-wide", "-o", "json")...)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parsing billing accounts: %w", err)
	}
	refs := make([]billingAccountRef, 0, len(list.Items))
	for _, it := range list.Items {
		refs = append(refs, billingAccountRef{Namespace: it.Metadata.Namespace, Name: it.Metadata.Name})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Namespace+"/"+refs[i].Name < refs[j].Namespace+"/"+refs[j].Name })
	return refs, nil
}

// projectAccounts maps each project to the billing account it is bound to.
func projectAccounts(ctx context.Context, datumctl, session string) (map[string]string, error) {
	out, err := runDatumctl(ctx, datumctl, nil,
		datumctlArgs(session, "get", "billingaccountbindings", "-A", "--platform-wide", "-o", "json")...)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				BillingAccountRef struct {
					Name string `json:"name"`
				} `json:"billingAccountRef"`
				ProjectRef struct {
					Name string `json:"name"`
				} `json:"projectRef"`
			} `json:"spec"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parsing billing account bindings: %w", err)
	}
	m := map[string]string{}
	for _, b := range list.Items {
		if b.Status.Phase == "Active" {
			m[b.Spec.ProjectRef.Name] = b.Metadata.Namespace + "/" + b.Spec.BillingAccountRef.Name
		}
	}
	return m, nil
}

// usagePoint is one day of one meter's usage for one project.
type usagePoint struct {
	Meter    string // meter name, e.g. "compute.datumapis.com/instance/memory-seconds"
	Unit     string // meter unit
	Project  string
	DimValue string // value of the price's dimension, "" if none
	Day      time.Time
	Value    float64
}

// queryUsage reads daily usage per project, and per price dimension, for a
// batch of billing accounts.
func queryUsage(ctx context.Context, datumctl, session string, accounts []billingAccountRef, start, end time.Time,
	dims []string, prices map[string]meterPrice, debug bool) ([]usagePoint, error) {

	groupings := []map[string]any{{"groupBy": []string{"project_name"}}}
	for _, d := range dims {
		groupings = append(groupings, map[string]any{"groupBy": []string{"project_name", d}})
	}
	query, err := json.Marshal(map[string]any{
		"apiVersion": "usage.billing.miloapis.com/v1alpha1",
		"kind":       "UsageQuery",
		"metadata":   map[string]any{"generateName": "scorecard-"},
		"spec": map[string]any{
			"startTime":       start.Format(time.RFC3339),
			"endTime":         end.Format(time.RFC3339),
			"granularity":     "Day",
			"timeZone":        "UTC",
			"billingAccounts": accounts,
			"groupings":       groupings,
		},
	})
	if err != nil {
		return nil, err
	}
	// --validate=false: client-side validation lists CRDs, which only
	// cluster admins may do; the server validates the query anyway.
	args := []string{"create", "-f", "-", "-o", "json", "--validate=false", "--platform-wide"}
	if debug {
		fmt.Fprintf(os.Stderr, "[datumctl %s] %s\n", strings.Join(args, " "), query)
	}
	out, err := runDatumctl(ctx, datumctl, query, datumctlArgs(session, args...)...)
	if err != nil {
		return nil, err
	}

	var result struct {
		Status struct {
			Meters []struct {
				MeterDefinition string `json:"meterDefinition"`
				MeterName       string `json:"meterName"`
				Unit            string `json:"unit"`
				Error           string `json:"error"`
				Groupings       []struct {
					GroupBy []string `json:"groupBy"`
					Series  []struct {
						Group  map[string]string `json:"group"`
						Points []struct {
							Start time.Time `json:"start"`
							Value string    `json:"value"`
						} `json:"points"`
					} `json:"series"`
				} `json:"groupings"`
			} `json:"meters"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("parsing UsageQuery result: %w", err)
	}

	var points []usagePoint
	for _, m := range result.Status.Meters {
		if m.Error != "" {
			return nil, fmt.Errorf("meter %s: %s", m.MeterDefinition, m.Error)
		}
		// Use the grouping that matches the price's dimension, or the
		// per-project one for meters priced without a dimension (or not
		// priced at all, so they can be reported).
		want := []string{"project_name"}
		if p, ok := prices[m.MeterName]; ok && p.Dimension != "" {
			want = append(want, p.Dimension)
		}
		for _, g := range m.Groupings {
			if strings.Join(g.GroupBy, ",") != strings.Join(want, ",") {
				continue
			}
			for _, s := range g.Series {
				dimValue := ""
				if len(want) > 1 {
					dimValue = s.Group[want[1]]
				}
				for _, pt := range s.Points {
					v, err := parseDecimal(pt.Value)
					if err != nil {
						return nil, fmt.Errorf("meter %s: value %q: %w", m.MeterDefinition, pt.Value, err)
					}
					if v == 0 {
						continue
					}
					points = append(points, usagePoint{
						Meter: m.MeterName, Unit: m.Unit, Project: s.Group["project_name"],
						DimValue: dimValue, Day: pt.Start.UTC(), Value: v,
					})
				}
			}
		}
	}
	return points, nil
}

// --- pricing -------------------------------------------------------------------------------

// ghostWeek is one week's ghost revenue, in USD, before discounts.
type ghostWeek struct {
	Total  float64            `json:"total"`
	ByItem map[string]float64 `json:"byItem"`
	// Usage is each item's priced usage, in its pricing unit.
	Usage map[string]float64 `json:"usage"`
	// RawUsage is the same usage in the meter's own unit.
	RawUsage map[string]float64 `json:"rawUsage"`
	// TierUsage splits a tiered item's usage by tier, in price list order.
	TierUsage map[string][]float64 `json:"tierUsage,omitempty"`
	// Accounts counts the billing accounts with usage of each item.
	Accounts map[string]int `json:"accounts"`
	accounts map[string]map[string]bool
}

// priceInfo describes how one price list item turns usage into dollars.
type priceInfo struct {
	Item        string     `json:"item"`
	Meter       string     `json:"meter"`
	MeterUnit   string     `json:"meterUnit,omitempty"`
	PricingUnit string     `json:"pricingUnit"`
	Factor      float64    `json:"factor,omitempty"`
	Dimension   string     `json:"dimension,omitempty"`
	Rates       []rateInfo `json:"rates"`
}

type rateInfo struct {
	Match string     `json:"match,omitempty"`
	Flat  *float64   `json:"flat,omitempty"`
	Tiers []tierInfo `json:"tiers,omitempty"`
}

type tierInfo struct {
	From  float64  `json:"from"`
	UpTo  *float64 `json:"upTo,omitempty"`
	Price float64  `json:"price"`
}

// unpricedUsage is usage that the price list does not price, in the meter's
// own unit, over the reported weeks.
type unpricedUsage struct {
	Meter  string  `json:"meter"`
	Unit   string  `json:"unit"`
	Value  string  `json:"dimensionValue,omitempty"`
	Reason string  `json:"reason"`
	Total  float64 `json:"total"`
}

type ghostResult struct {
	PriceList       string                `json:"priceList"`
	BillingAccounts int                   `json:"billingAccounts"`
	Prices          []priceInfo           `json:"prices"`
	Weeks           map[string]*ghostWeek `json:"weeks"`
	Unpriced        []unpricedUsage       `json:"unpriced,omitempty"`
}

// fetchGhostRevenue prices usage for the given weeks, oldest first.
func fetchGhostRevenue(ctx context.Context, cmd *cobra.Command, weeks []week) (*ghostResult, error) {
	session, _ := cmd.Flags().GetString("session")
	pricesSession, _ := cmd.Flags().GetString("prices-session")
	priceListName, _ := cmd.Flags().GetString("price-list")
	debug, _ := cmd.Flags().GetBool("debug")
	if pricesSession == "" {
		pricesSession = session
	}

	datumctl, err := findDatumctl()
	if err != nil {
		return nil, err
	}

	fmt.Fprintf(os.Stderr, "Reading price list %q...\n", priceListName)
	prices, err := loadPriceList(ctx, datumctl, pricesSession, priceListName)
	if err != nil {
		return nil, err
	}
	dimSet := map[string]bool{}
	for _, p := range prices {
		if p.Dimension != "" {
			dimSet[p.Dimension] = true
		}
	}
	dims := sortedKeys(dimSet)

	fmt.Fprintln(os.Stderr, "Listing billing accounts and project bindings...")
	accounts, err := listBillingAccounts(ctx, datumctl, session)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, fmt.Errorf("no billing accounts found")
	}
	projects, err := projectAccounts(ctx, datumctl, session)
	if err != nil {
		return nil, err
	}

	// Read from the start of the first week's month, so monthly tiers and
	// free allowances start from what was used earlier in the month.
	first := weeks[0].Start
	start := time.Date(first.Year(), first.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := weeks[len(weeks)-1].End

	var points []usagePoint
	for i := 0; i < len(accounts); i += 50 {
		batch := accounts[i:min(i+50, len(accounts))]
		fmt.Fprintf(os.Stderr, "Querying usage for billing accounts %d-%d of %d...\n", i+1, i+len(batch), len(accounts))
		p, err := queryUsage(ctx, datumctl, session, batch, start, end, dims, prices, debug)
		if err != nil {
			return nil, err
		}
		points = append(points, p...)
	}

	res := priceGhostUsage(points, prices, projects, weeks)
	res.PriceList = priceListName
	res.BillingAccounts = len(accounts)
	return res, nil
}

func priceGhostUsage(points []usagePoint, prices map[string]meterPrice, projects map[string]string, weeks []week) *ghostResult {
	res := &ghostResult{Weeks: map[string]*ghostWeek{}}
	weekOf := map[string]string{} // day -> week key
	for _, w := range weeks {
		res.Weeks[w.key()] = &ghostWeek{
			ByItem: map[string]float64{}, Usage: map[string]float64{}, RawUsage: map[string]float64{},
			TierUsage: map[string][]float64{}, Accounts: map[string]int{}, accounts: map[string]map[string]bool{},
		}
		for d := w.Start; d.Before(w.End); d = d.AddDate(0, 0, 1) {
			weekOf[d.Format("2006-01-02")] = w.key()
		}
	}

	unpriced := map[string]*unpricedUsage{}
	noteUnpriced := func(p usagePoint, reason string) {
		if _, inRange := weekOf[p.Day.Format("2006-01-02")]; !inRange {
			return
		}
		key := p.Meter + "|" + p.DimValue + "|" + reason
		if unpriced[key] == nil {
			unpriced[key] = &unpricedUsage{Meter: p.Meter, Unit: p.Unit, Value: p.DimValue, Reason: reason}
		}
		unpriced[key].Total += p.Value
	}

	// Usage per billing account, rate and day, in the pricing unit.
	type rateKey struct {
		account string
		meter   string
		rate    int
	}
	daily := map[rateKey]map[time.Time]float64{}
	meterUnits := map[string]string{}
	for _, p := range points {
		price, ok := prices[p.Meter]
		if !ok {
			noteUnpriced(p, "no price for this meter")
			continue
		}
		factor, ok := unitFactor(p.Unit, price.Unit)
		if !ok {
			noteUnpriced(p, fmt.Sprintf("no conversion from %s to %s", p.Unit, price.Unit))
			continue
		}
		_, idx, ok := price.rateFor(p.DimValue)
		if !ok {
			noteUnpriced(p, fmt.Sprintf("no rate for %s=%q", price.Dimension, p.DimValue))
			continue
		}
		account, ok := projects[p.Project]
		if !ok {
			account = "project:" + p.Project // unbound: its own allowance
		}
		k := rateKey{account, p.Meter, idx}
		if daily[k] == nil {
			daily[k] = map[time.Time]float64{}
		}
		daily[k][p.Day] += p.Value * factor
		meterUnits[p.Meter] = p.Unit
		if wk, ok := weekOf[p.Day.Format("2006-01-02")]; ok {
			gw := res.Weeks[wk]
			gw.RawUsage[price.Item] += p.Value
			if gw.accounts[price.Item] == nil {
				gw.accounts[price.Item] = map[string]bool{}
			}
			gw.accounts[price.Item][account] = true
		}
	}

	for k, byDay := range daily {
		price := prices[k.meter]
		rate := price.Rates[k.rate]
		days := make([]time.Time, 0, len(byDay))
		for d := range byDay {
			days = append(days, d)
		}
		sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })

		used := 0.0 // month to date, for tiers
		var month time.Month
		for _, d := range days {
			if d.Month() != month {
				month, used = d.Month(), 0
			}
			qty := byDay[d]
			amount := qty * rate.Flat
			var split []float64
			if len(rate.Tiers) > 0 {
				split = tieredSplit(rate.Tiers, used, qty)
				amount = tieredAmount(rate.Tiers, used, qty)
			}
			used += qty
			if wk, ok := weekOf[d.Format("2006-01-02")]; ok {
				gw := res.Weeks[wk]
				gw.Total += amount
				gw.ByItem[price.Item] += amount
				gw.Usage[price.Item] += qty
				if split != nil {
					if gw.TierUsage[price.Item] == nil {
						gw.TierUsage[price.Item] = make([]float64, len(split))
					}
					for i, q := range split {
						gw.TierUsage[price.Item][i] += q
					}
				}
			}
		}
	}

	for _, gw := range res.Weeks {
		for item, set := range gw.accounts {
			gw.Accounts[item] = len(set)
		}
	}
	for _, k := range sortedKeys(unpriced) {
		res.Unpriced = append(res.Unpriced, *unpriced[k])
	}
	for _, meter := range sortedKeys(prices) {
		p := prices[meter]
		info := priceInfo{Item: p.Item, Meter: meter, MeterUnit: meterUnits[meter], PricingUnit: p.Unit, Dimension: p.Dimension}
		if info.MeterUnit != "" {
			info.Factor, _ = unitFactor(info.MeterUnit, p.Unit)
		}
		for _, r := range p.Rates {
			ri := rateInfo{Match: r.MatchValue}
			if len(r.Tiers) == 0 {
				flat := r.Flat
				ri.Flat = &flat
			}
			for _, t := range r.Tiers {
				ti := tierInfo{From: t.From, Price: t.Price}
				if !math.IsInf(t.UpTo, 1) {
					upTo := t.UpTo
					ti.UpTo = &upTo
				}
				ri.Tiers = append(ri.Tiers, ti)
			}
			info.Rates = append(info.Rates, ri)
		}
		res.Prices = append(res.Prices, info)
	}
	return res
}

// --- output ----------------------------------------------------------------------------------

func ghostRows(weeks []week, res *ghostResult, detail bool) []metricRow {
	totals := map[string]float64{}
	items := map[string]bool{}
	for _, w := range weeks {
		if gw, ok := res.Weeks[w.key()]; ok {
			totals[w.key()] = gw.Total
			for it := range gw.ByItem {
				items[it] = true
			}
		}
	}
	var rows []metricRow
	if detail {
		for _, it := range sortedKeys(items) {
			values := map[string]float64{}
			for _, w := range weeks {
				if gw, ok := res.Weeks[w.key()]; ok {
					values[w.key()] = gw.ByItem[it]
				}
			}
			rows = append(rows, metricRow{Label: "  " + it, Values: values, format: fmtDollars})
		}
	}
	rows = append(rows,
		metricRow{Label: "Usage Ghost Revenue", Values: totals, format: fmtDollars},
		metricRow{Label: "  week over week", Values: weekOverWeek(weeks, totals), format: fmtPercentChange},
	)
	return rows
}

func printGhostWarnings(res *ghostResult) {
	for _, u := range res.Unpriced {
		what := u.Meter
		if u.Value != "" {
			what += " (" + u.Value + ")"
		}
		fmt.Fprintf(os.Stderr, "warning: not counted: %s, %s %s: %s\n", what, strconv.FormatFloat(u.Total, 'g', 4, 64), u.Unit, u.Reason)
	}
}

func runGhostRevenue(cmd *cobra.Command, args []string) error {
	outputJSON, _ := cmd.Flags().GetBool("json")
	weeks, err := platformWeeks(cmd)
	if err != nil {
		return err
	}
	// The week before the first gives the first column its change.
	withPrev := append([]week{weekBefore(weeks)}, weeks...)
	res, err := fetchGhostRevenue(cmd.Context(), cmd, withPrev)
	if err != nil {
		return err
	}
	rows := ghostRows(withPrev, res, true)

	if outputJSON {
		return printMetricJSON(weeks, rows, map[string]any{"detail": res})
	}
	fmt.Println()
	printMetricTable("Usage Ghost Revenue", weeks, rows)
	printGhostWarnings(res)
	return nil
}
