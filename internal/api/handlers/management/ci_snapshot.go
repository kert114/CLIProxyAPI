package management

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

func (h *Handler) GetCISnapshot(c *gin.Context) {
	host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		c.JSON(http.StatusForbidden, gin.H{"error": "CI status is available only on localhost"})
		return
	}
	data := readCISnapshot()
	if data == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "CI snapshot unavailable"})
		return
	}
	c.Data(http.StatusOK, "application/json", data)
}

func readCISnapshot() []byte {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	const maxBytes = 8 << 20
	if !filepath.IsAbs(home) {
		return nil
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil
	}
	defer closeCISnapshot(root)
	dir := ""
	for _, part := range []string{"60x", "gt", ".ciwatch", "board"} {
		dir = filepath.Join(dir, part)
		info, err := root.Lstat(dir)
		if err != nil || !info.IsDir() {
			return nil
		}
	}
	path := filepath.Join(dir, "data.json")
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil
	}
	f, err := root.Open(path)
	if err != nil {
		return nil
	}
	defer closeCISnapshot(f)
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) > maxBytes || !utf8.Valid(data) || !ojson.ValidBytes(data) {
		return nil
	}
	return projectCISnapshot(ojson.ParseBytes(data))
}

func projectCISnapshot(src ojson.Result) []byte {
	if !src.IsObject() {
		return nil
	}
	keys := []string{"generated_at", "errors", "windows", "runs", "local", "notes"}
	if src.Get("locations").Exists() {
		keys = append(keys, "locations")
	}
	if review := src.Get("review"); review.Type != ojson.Null {
		if !review.IsObject() {
			return nil
		}
		keys = append(keys, "review.generated_at", "review.summary", "review.findings")
	}
	doc := ojson.NewDocString("{}")
	for _, key := range keys {
		value := src.Get(key)
		if !validCIField(key, value) || doc.SetRaw(key, value.Raw) != nil {
			return nil
		}
	}
	var trend ojson.Result
	src.ForEach(func(key, value ojson.Result) bool {
		if key.String() == "spend_trend" {
			if trend.Exists() {
				trend = ojson.Parse("null")
				return false
			}
			trend = value
		}
		return true
	})
	if trend.Exists() {
		raw := "null"
		if validCISpendTrend(trend) {
			raw = trend.Raw
		}
		if doc.SetRaw("spend_trend", raw) != nil {
			return nil
		}
	}
	return doc.Bytes()
}

func validCIField(key string, value ojson.Result) bool {
	switch key {
	case "generated_at", "review.generated_at":
		_, err := time.Parse(time.RFC3339, value.String())
		return value.Type == ojson.String && err == nil
	case "review.summary":
		return value.Type == ojson.String
	}
	if !value.IsArray() {
		return false
	}
	valid := true
	value.ForEach(func(_, item ojson.Result) bool {
		switch key {
		case "errors", "notes", "review.findings":
			valid = item.Type == ojson.String
		case "locations":
			valid = item.IsObject() && item.Get("name").Type == ojson.String &&
				item.Get("where").Type == ojson.String && item.Get("when").Type == ojson.String
		default:
			valid = item.IsObject()
		}
		return valid
	})
	return valid
}

// Require every key and count members separately so duplicate keys cannot
// carry unchecked values through the raw JSON projection.
func exactCIKeys(obj ojson.Result, keys ...string) bool {
	if !obj.IsObject() {
		return false
	}
	n := 0
	obj.ForEach(func(_, _ ojson.Result) bool {
		n++
		return n <= len(keys)
	})
	if n != len(keys) {
		return false
	}
	for _, key := range keys {
		if !obj.Get(key).Exists() {
			return false
		}
	}
	return true
}

// time.Parse also accepts single-digit hours, comma fractions and out-of-range offsets.
var ciSpendTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func validCISpendTrend(trend ojson.Result) bool {
	if !exactCIKeys(trend, "generated_at", "price_basis", "start", "end", "partial_date", "repos") ||
		trend.Get("price_basis").String() != "list" {
		return false
	}
	generated := trend.Get("generated_at")
	if len(generated.Str) > 40 || !ciSpendTimestamp.MatchString(generated.Str) || !validCIField("generated_at", generated) {
		return false
	}
	start, err := time.Parse(time.DateOnly, trend.Get("start").String())
	if err != nil {
		return false
	}
	end, err := time.Parse(time.DateOnly, trend.Get("end").String())
	if err != nil || end.Before(start) || end.After(start.AddDate(0, 0, 399)) {
		return false
	}
	if partial := trend.Get("partial_date"); partial.Type != ojson.Null {
		date, err := time.Parse(time.DateOnly, partial.String())
		if err != nil || date.Before(start) || date.After(end) {
			return false
		}
	}

	names := [...]string{"ai-brain-platform", "ai-brain-pipelines"}
	repos := trend.Get("repos")
	if !repos.IsArray() {
		return false
	}
	n := 0
	valid := true
	repos.ForEach(func(_, repo ojson.Result) bool {
		valid = n < len(names) && exactCIKeys(repo, "name", "days") &&
			repo.Get("name").String() == names[n] && validCISpendDays(repo.Get("days"), start, end)
		n++
		return valid
	})
	return valid && n == len(names)
}

func validCISpendDays(days ojson.Result, start, end time.Time) bool {
	if !days.IsArray() {
		return false
	}
	next := start
	valid := true
	days.ForEach(func(_, day ojson.Result) bool {
		valid = !next.After(end) && validCISpendDay(day, next)
		next = next.AddDate(0, 0, 1)
		return valid
	})
	return valid && next.After(end)
}

func validCISpendDay(day ojson.Result, date time.Time) bool {
	fields := []string{"date", "total", "blacksmith", "github_hosted", "product_branch", "product_prs", "maintenance_prs"}
	if !exactCIKeys(day, fields...) || day.Get("date").String() != date.Format(time.DateOnly) {
		return false
	}
	for _, key := range fields[1:] {
		value := day.Get(key)
		if value.Type == ojson.Null {
			continue
		}
		if value.Type != ojson.Number {
			return false
		}
		// JSON syntax excludes NaN and infinity. Check overflow and reject
		// negative mantissas even when they round to zero.
		if _, err := strconv.ParseFloat(value.Raw, 64); err != nil {
			return false
		}
		if strings.HasPrefix(value.Raw, "-") {
			mantissa, _, _ := strings.Cut(strings.ToLower(value.Raw), "e")
			if strings.ContainsAny(mantissa, "123456789") {
				return false
			}
		}
		if (key == "product_prs" || key == "maintenance_prs") && strings.ContainsAny(value.Raw, ".eE") {
			return false
		}
	}
	return true
}

func closeCISnapshot(c io.Closer) {
	if err := c.Close(); err != nil {
		log.Warn("Failed to close CI snapshot resource")
	}
}
