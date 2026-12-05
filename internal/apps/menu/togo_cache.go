package menu

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // Square product photos arrive as any of these
	"image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/mrdon/kit/internal/apps/square"
)

// Square, as the wall reads it: cached.
//
// Every wall polls its version every few seconds and the version expands the
// panels, so reading Square on each poll would call it thousands of times a
// day to learn nothing. The shop is read at most every toGoTTL instead, and a
// failed read keeps the last good copy, up to toGoStale, so a Square outage
// does not blank a panel that was right an hour ago.
//
// Photos are fetched, shrunk and kept as data URIs with the catalog. The page
// is self-contained by design (see Panel.validate): the wall never fetches at
// paint time, and a phone photo straight off Square runs to megabytes.
const (
	toGoTTL      = 10 * time.Minute
	toGoStale    = 6 * time.Hour
	toGoTimeout  = 20 * time.Second
	toGoPhotoMax = 720 // px on the long edge, about twice the panel's width
	// A photo smaller than this looks soft on the wall, and one more than
	// toGoPhotoRatio times as long as it is wide loses most of itself to the
	// panel's crop. Either way the item is left off rather than shown badly.
	toGoPhotoMinLong  = 600
	toGoPhotoMinShort = 400
	toGoPhotoRatio    = 2.0
)

// toGoShopData is one tenant's shop as of one read.
type toGoShopData struct {
	sections []square.ShopSection
	images   map[string]string // item id -> data URI
	at       time.Time
}

type toGoCache struct {
	mu      sync.Mutex // held through a refresh, so concurrent polls read Square once
	tenants map[uuid.UUID]*toGoShopData
	// read is the Square call, swapped in tests.
	read func(ctx context.Context, tenantID uuid.UUID, loc *time.Location) ([]square.ShopSection, error)
	// photo fetches one image's bytes, swapped in tests.
	photo func(ctx context.Context, url string) ([]byte, error)
}

var toGoShop = &toGoCache{
	tenants: map[uuid.UUID]*toGoShopData{},
	read:    readSquareShop,
	photo:   fetchPhoto,
}

// get returns the tenant's shop, reading Square when the copy is older than
// toGoTTL. loc is called only on a read, since looking up the zone costs a
// query the cached path should not pay.
func (c *toGoCache) get(ctx context.Context, tenantID uuid.UUID, loc func() *time.Location) (*toGoShopData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := timeNow()
	have := c.tenants[tenantID]
	if have != nil && now.Sub(have.at) < toGoTTL {
		return have, nil
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), toGoTimeout)
	defer cancel()
	sections, err := c.read(rctx, tenantID, loc())
	if err != nil {
		slog.Warn("reading the Square shop for the menu board", "tenant_id", tenantID, "error", err)
		if have != nil && now.Sub(have.at) < toGoStale {
			return have, nil
		}
		return nil, err
	}
	fresh := &toGoShopData{sections: sections, images: c.photos(rctx, tenantID, sections, have), at: now}
	c.tenants[tenantID] = fresh
	return fresh, nil
}

// photos shrinks every to-go item's photo, reusing the last copy's when the
// URL has not changed: Square gives a replaced photo a new URL.
func (c *toGoCache) photos(ctx context.Context, tenantID uuid.UUID, sections []square.ShopSection, have *toGoShopData) map[string]string {
	prevURL := map[string]string{}
	if have != nil {
		for _, sec := range have.sections {
			for _, it := range sec.Items {
				prevURL[it.ID] = it.ImageURL
			}
		}
	}
	out := map[string]string{}
	for _, sec := range sections {
		if !isToGoSection(sec.Name) {
			continue
		}
		for _, it := range sec.Items {
			if it.ImageURL == "" {
				continue
			}
			if have != nil && prevURL[it.ID] == it.ImageURL && have.images[it.ID] != "" {
				out[it.ID] = have.images[it.ID]
				continue
			}
			uri, err := c.shrink(ctx, it.ImageURL)
			if err != nil {
				slog.Warn("fetching a Square photo for the menu board", "tenant_id", tenantID, "item", it.Name, "error", err)
				continue
			}
			out[it.ID] = uri
		}
	}
	return out
}

func (c *toGoCache) shrink(ctx context.Context, url string) (string, error) {
	raw, err := c.photo(ctx, url)
	if err != nil {
		return "", err
	}
	small, err := shrinkJPEG(raw, toGoPhotoMax, goodPhoto)
	if err != nil {
		return "", err
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(small), nil
}

func readSquareShop(ctx context.Context, tenantID uuid.UUID, loc *time.Location) ([]square.ShopSection, error) {
	app := square.Instance()
	if app == nil {
		return nil, errors.New("square app is not running")
	}
	client, err := app.LoadClient(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("loading square client: %w", err)
	}
	return client.ShopCatalog(ctx, loc, timeNow())
}

// photoLimit caps a download; a product photo bigger than this is not one.
const photoLimit = 20 << 20

func fetchPhoto(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("building photo request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching photo: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching photo: status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, photoLimit))
	if err != nil {
		return nil, fmt.Errorf("reading photo: %w", err)
	}
	return raw, nil
}

// goodPhoto refuses a photo too small or too stretched for the panel.
func goodPhoto(w, h int) error {
	long, short := max(w, h), min(w, h)
	switch {
	case long < toGoPhotoMinLong || short < toGoPhotoMinShort:
		return fmt.Errorf("photo is %dx%d, under the %dx%d the wall needs", w, h, toGoPhotoMinLong, toGoPhotoMinShort)
	case float64(long)/float64(short) > toGoPhotoRatio:
		return fmt.Errorf("photo is %dx%d, too stretched for the panel", w, h)
	}
	return nil
}

// shrinkJPEG fits an image within maxDim on its long edge, never enlarging
// it, and re-encodes it as JPEG. check, when set, can refuse the photo on
// its original size.
func shrinkJPEG(raw []byte, maxDim int, check func(w, h int) error) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("decoding photo: %w", err)
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return nil, errors.New("photo has a zero dimension")
	}
	if check != nil {
		if err := check(w, h); err != nil {
			return nil, err
		}
	}
	out := image.Image(src)
	if long := max(w, h); long > maxDim {
		nw, nh := max(1, w*maxDim/long), max(1, h*maxDim/long)
		dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Src, nil)
		out = dst
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: 82}); err != nil {
		return nil, fmt.Errorf("encoding photo: %w", err)
	}
	return buf.Bytes(), nil
}
