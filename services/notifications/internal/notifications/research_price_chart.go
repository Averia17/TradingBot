package notifications

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

const chartPriceScale = 100_000_000

var (
	chartClosePrice = regexp.MustCompile(`^[0-9]{1,20}\.[0-9]{8}$`)
	chartFont       = sync.OnceValues(func() (*opentype.Font, error) { return opentype.Parse(goregular.TTF) })
	chartZone       = time.FixedZone("МСК", 3*60*60)
)

type researchPriceChart struct {
	CompletedAt time.Time  `json:"completed_at"`
	Closes      [][]string `json:"closes"`
}

type paperPricePoint struct {
	date  time.Time
	price *big.Int // USD scaled by chartPriceScale.
}

type paperPriceHistory struct {
	completedAt time.Time
	points      []paperPricePoint
}

func (c *researchPriceChart) history() paperPriceHistory {
	if c == nil || c.CompletedAt.IsZero() || len(c.Closes) < 2 || len(c.Closes) > 60 {
		return paperPriceHistory{}
	}
	history := paperPriceHistory{completedAt: c.CompletedAt, points: make([]paperPricePoint, 0, len(c.Closes))}
	var previous time.Time
	for _, close := range c.Closes {
		if len(close) != 2 || !chartClosePrice.MatchString(close[1]) {
			return paperPriceHistory{}
		}
		date, err := time.Parse(time.DateOnly, close[0])
		price, _ := new(big.Int).SetString(strings.Replace(close[1], ".", "", 1), 10)
		if err != nil || !date.After(previous) || date.After(c.CompletedAt) || price.Sign() <= 0 {
			return paperPriceHistory{}
		}
		history.points = append(history.points, paperPricePoint{date, price})
		previous = date
	}
	return history
}

func (c *PortfolioCommands) sendResearchChart(ctx context.Context, replyTo int64, symbol string, history paperPriceHistory) error {
	if len(history.points) == 0 {
		return c.telegram.Send(ctx, "Архив цен для графика "+symbol+" недоступен.")
	}
	png, err := renderResearchChart(symbol, history)
	if err != nil {
		return fmt.Errorf("render research chart: %w", err)
	}
	caption := fmt.Sprintf("%s · %d торговых сессий\nАнализ завершён %s\nСкорректированные цены закрытия в USD · Yahoo Finance, архив TradingAgents",
		symbol, len(history.points), history.completedAt.In(chartZone).Format("02.01.2006 в 15:04:05 MST"))
	return c.telegram.sendPhoto(ctx, replyTo, symbol+"-price.png", caption, png)
}

func renderResearchChart(symbol string, history paperPriceHistory) ([]byte, error) {
	const (
		width      = 1040
		height     = 570
		left       = 148
		top        = 150
		bottom     = 442
		lastCloseX = 790
		analysisX  = 826
	)
	background := color.RGBA{16, 24, 39, 255}
	panel := color.RGBA{25, 36, 54, 255}
	grid := color.RGBA{55, 70, 91, 255}
	foreground := color.RGBA{237, 244, 251, 255}
	muted := color.RGBA{173, 193, 214, 255}
	series := color.RGBA{82, 222, 194, 255}
	marker := color.RGBA{255, 195, 109, 255}
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(background), image.Point{}, draw.Src)
	draw.Draw(canvas, image.Rect(analysisX, top, width-40, bottom), image.NewUniform(panel), image.Point{}, draw.Src)

	faceFont, err := chartFont()
	if err != nil {
		return nil, err
	}
	titleFace, err := opentype.NewFace(faceFont, &opentype.FaceOptions{Size: 44, DPI: 72})
	if err != nil {
		return nil, err
	}
	defer titleFace.Close()
	face, err := opentype.NewFace(faceFont, &opentype.FaceOptions{Size: 22, DPI: 72})
	if err != nil {
		return nil, err
	}
	defer face.Close()
	text := font.Drawer{Dst: canvas, Face: face}
	write := func(x, y int, label string, ink color.Color) {
		text.Dot = fixed.P(x, y)
		text.Src = image.NewUniform(ink)
		text.DrawString(label)
	}
	text.Face = titleFace
	write(44, 66, symbol, foreground)
	text.Face = face
	write(45, 105, fmt.Sprintf("Скорректированное закрытие · USD · %d сессий", len(history.points)), muted)

	low, high := chartPriceBounds(history.points)
	span := new(big.Int).Sub(high, low)
	for row := range 5 {
		y := top + row*(bottom-top)/4
		level := new(big.Int).Mul(span, big.NewInt(int64(row)))
		level.Quo(level, big.NewInt(4)).Sub(high, level)
		label := chartPriceLabel(level, span)
		write(left-18-text.MeasureString(label).Ceil(), y+7, label, muted)
		draw.Draw(canvas, image.Rect(left, y, analysisX, y+1), image.NewUniform(grid), image.Point{}, draw.Src)
	}

	last := len(history.points) - 1
	xAt := func(i int) int { return left + i*(lastCloseX-left)/last }
	path := vector.NewRasterizer(width, height)
	var previous image.Point
	for i, point := range history.points {
		heightFromLow := new(big.Int).Sub(point.price, low)
		heightFromLow.Mul(heightFromLow, big.NewInt(bottom-top)).Quo(heightFromLow, span)
		pixel := image.Pt(xAt(i), bottom-int(heightFromLow.Int64()))
		if i > 0 {
			chartSegment(path, previous, pixel)
		}
		previous = pixel
	}
	path.Draw(canvas, canvas.Bounds(), image.NewUniform(series), image.Point{})

	for i := range min(4, len(history.points)) {
		index := i * last / (min(4, len(history.points)) - 1)
		label := history.points[index].date.Format("02.01")
		write(xAt(index)-text.MeasureString(label).Ceil()/2, bottom+37, label, muted)
	}
	for y := top; y < bottom; y += 14 {
		draw.Draw(canvas, image.Rect(analysisX, y, analysisX+3, min(y+7, bottom)), image.NewUniform(marker), image.Point{}, draw.Src)
	}
	completed := history.completedAt.In(chartZone)
	write(analysisX+14, top+45, "Анализ", marker)
	write(analysisX+14, top+72, "завершён", marker)
	write(analysisX+14, top+112, completed.Format("02.01.2006"), foreground)
	write(analysisX+14, top+140, completed.Format("15:04 MST"), foreground)
	write(45, height-34, "Yahoo Finance · архив TradingAgents", muted)
	var output bytes.Buffer
	if err := png.Encode(&output, canvas); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func chartPriceBounds(points []paperPricePoint) (*big.Int, *big.Int) {
	low, high := new(big.Int).Set(points[0].price), new(big.Int).Set(points[0].price)
	for _, point := range points[1:] {
		if point.price.Cmp(low) < 0 {
			low.Set(point.price)
		}
		if point.price.Cmp(high) > 0 {
			high.Set(point.price)
		}
	}
	padding := new(big.Int).Sub(high, low)
	if padding.Sign() == 0 {
		padding.Set(high)
	}
	padding.Quo(padding, big.NewInt(12))
	if padding.Sign() == 0 {
		padding.SetInt64(1)
	}
	low.Sub(low, padding)
	if low.Sign() < 0 {
		low.SetInt64(0)
	}
	return low, high.Add(high, padding)
}

func chartPriceLabel(level, span *big.Int) string {
	value := new(big.Rat).SetFrac(level, big.NewInt(chartPriceScale))
	if places := len(level.String()) - 8; places > 7 {
		exponent := places - 1
		unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exponent)), nil)
		return fmt.Sprintf("%se%d", value.Quo(value, new(big.Rat).SetInt(unit)).FloatString(3), exponent)
	}
	return value.FloatString(max(2, 9-len(span.String())))
}

func chartSegment(path *vector.Rasterizer, a, b image.Point) {
	dx, dy := float64(b.X-a.X), float64(b.Y-a.Y)
	length := math.Hypot(dx, dy)
	x, y := float32(-2*dy/length), float32(2*dx/length)
	path.MoveTo(float32(a.X)+x, float32(a.Y)+y)
	path.LineTo(float32(b.X)+x, float32(b.Y)+y)
	path.LineTo(float32(b.X)-x, float32(b.Y)-y)
	path.LineTo(float32(a.X)-x, float32(a.Y)-y)
	path.ClosePath()
}
