package handlers

import (
	"database/sql"
	"errors"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

// A listing price buys one pack of a product. A list line may instead hold a
// recipe amount such as 600 g, so it must become a number of packs first.

type dimension int

const (
	pieces dimension = iota // counted one by one, e.g. 3 eggs
	packs                   // already counts packs, e.g. 2 bags
	mass
	volume
)

type unitSize struct {
	dim dimension
	// Size in grams or millilitres. One for pieces and packs.
	base int64
}

var unitSizes = map[string]unitSize{
	"": {packs, 1}, "pack": {packs, 1}, "packs": {packs, 1}, "packet": {packs, 1}, "packets": {packs, 1},
	"bag": {packs, 1}, "bags": {packs, 1}, "bottle": {packs, 1}, "bottles": {packs, 1},
	"can": {packs, 1}, "cans": {packs, 1}, "tin": {packs, 1}, "tins": {packs, 1},
	"jar": {packs, 1}, "jars": {packs, 1}, "box": {packs, 1}, "boxes": {packs, 1},
	"carton": {packs, 1}, "cartons": {packs, 1},

	"piece": {pieces, 1}, "pieces": {pieces, 1}, "pc": {pieces, 1}, "pcs": {pieces, 1},
	"each": {pieces, 1}, "item": {pieces, 1}, "items": {pieces, 1}, "stk": {pieces, 1}, "stück": {pieces, 1},

	"g": {mass, 1}, "gram": {mass, 1}, "grams": {mass, 1},
	"kg": {mass, 1000}, "kilogram": {mass, 1000}, "kilograms": {mass, 1000},

	"ml": {volume, 1}, "milliliter": {volume, 1}, "milliliters": {volume, 1}, "millilitre": {volume, 1}, "millilitres": {volume, 1},
	"cl": {volume, 10}, "dl": {volume, 100},
	"l": {volume, 1000}, "liter": {volume, 1000}, "liters": {volume, 1000}, "litre": {volume, 1000}, "litres": {volume, 1000},
}

func lookupUnit(unit string) (unitSize, bool) {
	size, ok := unitSizes[strings.ToLower(strings.TrimSuffix(strings.TrimSpace(unit), "."))]
	return size, ok
}

// purchase says how a line is charged: a number of price units in thousandths,
// matching the three decimals of the quantity columns.
type purchase struct {
	millis    int64
	priceUnit string // what one listing price buys, e.g. "500 g pack" or "kg"
}

// planPurchase converts a line's amount into packs of its product, rounded up
// to whole packs. It reports false when the units cannot be compared, for
// example grams of a product listed by the piece. Such a line stays unpriced.
func planPurchase(quantity float64, unit, productUnit string, packSize sql.NullFloat64) (purchase, bool) {
	need := int64(math.Round(quantity * 1000))
	if need <= 0 {
		need = 1000
	}
	size := int64(0)
	if packSize.Valid {
		size = int64(math.Round(packSize.Float64 * 1000))
	}
	sized := size > 0
	want, ok := lookupUnit(unit)
	sold, known := lookupUnit(productUnit)
	// A weight without a pack size is loose produce, priced per kilogram.
	loose := known && !sized && sold.dim == mass && sold.base == 1000

	if ok && want.dim == packs {
		// A bare number counts whatever the listing sells. A "bag" of loose
		// produce has no known weight.
		if strings.TrimSpace(unit) != "" {
			return purchase{need, unit}, !loose
		}
		if loose {
			return purchase{need, productUnit}, true
		}
		return purchase{need, "item"}, true
	}
	if !ok || !known || want.dim != sold.dim {
		return purchase{}, false
	}
	need *= want.base
	if loose {
		return purchase{ceilDiv(need, sold.base), productUnit}, true
	}
	label := productUnit
	if sized {
		label = strconv.FormatFloat(float64(size)/1000, 'f', -1, 64) + " " + productUnit + " pack"
	} else if sold.dim == pieces || sold.base == 1000 {
		size = 1000 // listed as one piece or one liter
	} else {
		return purchase{}, false // "g" or "ml" alone does not say how much one price buys
	}
	return purchase{ceilDiv(need, size*sold.base) * 1000, label}, true
}

func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

var errCentRange = errors.New("line exceeds exact cent range")

// priceCents multiplies exact cents by thousandths of a pack and rounds once,
// half away from zero, like PostgreSQL ROUND(price * quantity, 2).
func (p purchase) priceCents(unitCents int64) (int64, error) {
	negative := unitCents < 0
	if negative {
		unitCents = -unitCents
	}
	hi, lo := bits.Mul64(uint64(unitCents), uint64(p.millis))
	lo, carry := bits.Add64(lo, 500, 0)
	hi += carry
	if hi >= 1000 {
		return 0, errCentRange
	}
	q, _ := bits.Div64(hi, lo, 1000)
	if q > 1<<53-1 {
		return 0, errCentRange
	}
	if negative {
		return -int64(q), nil
	}
	return int64(q), nil
}
