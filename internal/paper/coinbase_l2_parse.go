package paper

import (
	"bytes"
	"encoding/json"
	"strings"

	"piquant-live/internal/marketdata"
)

// cbL2Change is one book change of an l2update message.
type cbL2Change struct {
	lvl marketdata.PriceLevel
	bid bool
}

var (
	cbL2UpdatePrefix = []byte(`{"type":"l2update","product_id":"`)
	cbL2ChangesKey   = []byte(`","changes":[`)
	cbL2BuyKey       = []byte(`["buy","`)
	cbL2SellKey      = []byte(`["sell","`)
	cbL2SepKey       = []byte(`","`)
	cbL2EndKey       = []byte(`"]`)
	cbL2TimeKey      = []byte(`,"time":"`)
)

// parseL2Update reads an l2update in exactly the layout Coinbase sends, without allocating. Anything else, down to one
// unexpected byte, returns ok = false so that decodeL2Update (encoding/json) decides. Unusable levels are skipped, as
// parseLevel does.
func parseL2Update(p []byte, dst []cbL2Change) (product []byte, changes []cbL2Change, ok bool) {
	if !bytes.HasPrefix(p, cbL2UpdatePrefix) {
		return nil, dst, false
	}
	p = p[len(cbL2UpdatePrefix):]
	n := 0
	for n < len(p) && (p[n] >= 'A' && p[n] <= 'Z' || p[n] >= '0' && p[n] <= '9' || p[n] == '-') {
		n++
	}
	product = p[:n]
	if p = p[n:]; n == 0 || !bytes.HasPrefix(p, cbL2ChangesKey) {
		return nil, dst, false
	}
	p = p[len(cbL2ChangesKey):]
	for len(p) > 0 && p[0] != ']' {
		var ch cbL2Change
		switch {
		case bytes.HasPrefix(p, cbL2BuyKey):
			ch.bid = true
			p = p[len(cbL2BuyKey):]
		case bytes.HasPrefix(p, cbL2SellKey):
			p = p[len(cbL2SellKey):]
		default:
			return nil, dst, false
		}
		var priceOK, sizeOK bool
		if ch.lvl.Price, p, priceOK = takeDecimal(p); !priceOK || !bytes.HasPrefix(p, cbL2SepKey) {
			return nil, dst, false
		}
		if ch.lvl.Size, p, sizeOK = takeDecimal(p[len(cbL2SepKey):]); !sizeOK || !bytes.HasPrefix(p, cbL2EndKey) {
			return nil, dst, false
		}
		p = p[len(cbL2EndKey):]
		if ch.lvl.Price > 0 {
			dst = append(dst, ch)
		}
		switch {
		case len(p) > 1 && p[0] == ',' && p[1] == '[':
			p = p[1:]
		case len(p) > 0 && p[0] == ']':
		default:
			return nil, dst, false
		}
	}
	if len(p) == 0 {
		return nil, dst, false
	}
	p = p[1:]
	if bytes.HasPrefix(p, cbL2TimeKey) {
		p = p[len(cbL2TimeKey):]
		n = 0
		for n < len(p) && (p[n] >= '0' && p[n] <= '9' || p[n] == '-' || p[n] == ':' || p[n] == '.' || p[n] == 'T' || p[n] == 'Z') {
			n++
		}
		if n >= len(p) || p[n] != '"' {
			return nil, dst, false
		}
		p = p[n+1:]
	}
	if len(p) != 1 || p[0] != '}' {
		return nil, dst, false
	}
	return product, dst, true
}

// takeDecimal reads a plain decimal (digits with at most one point) off the front of p.
func takeDecimal(p []byte) (v float64, rest []byte, ok bool) {
	n := 0
	for n < len(p) && (p[n] >= '0' && p[n] <= '9' || p[n] == '.') {
		n++
	}
	v, ok = marketdata.ParseFastFloat(p[:n])
	return v, p[n:], ok
}

// decodeL2Update is the general path, for any JSON layout.
func decodeL2Update(p []byte, dst []cbL2Change) (product []byte, changes []cbL2Change, ok bool) {
	var msg cbL2UpdateMsg
	if err := json.Unmarshal(p, &msg); err != nil || msg.ProductID == "" {
		return nil, dst, false
	}
	for _, ch := range msg.Changes {
		if lvl, ok := parseLevel(ch[1], ch[2]); ok {
			dst = append(dst, cbL2Change{lvl: lvl, bid: strings.EqualFold(ch[0], "buy")})
		}
	}
	return []byte(msg.ProductID), dst, true
}
