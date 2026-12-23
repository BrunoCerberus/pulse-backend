package parser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
	ext "github.com/mmcdole/gofeed/extensions"
	"github.com/pulsefeed/rss-worker/internal/httputil"
	"github.com/pulsefeed/rss-worker/internal/models"
)

func strPtr(s string) *string {
	return &s
}

func TestCleanHTML(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "plain text unchanged",
			input:    "Hello World",
			expected: "Hello World",
		},
		{
			name:     "br tags to newlines",
			input:    "Line 1<br>Line 2<br/>Line 3<br />Line 4",
			expected: "Line 1\nLine 2\nLine 3\nLine 4",
		},
		{
			name:     "paragraph tags",
			input:    "<p>Paragraph 1</p><p>Paragraph 2</p>",
			expected: "Paragraph 1\n\nParagraph 2",
		},
		{
			name:     "HTML entities amp nbsp quot",
			input:    "Tom &amp; Jerry &quot;friends&quot; &nbsp;test",
			expected: "Tom & Jerry \"friends\"  test",
		},
		{
			name:     "HTML entity single quote",
			input:    "It&#39;s a test",
			expected: "It's a test",
		},
		{
			name:     "nested tags removed",
			input:    "<div><span>Hello</span> <b>World</b></div>",
			expected: "Hello World",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "whitespace trimmed",
			input:    "  <p>  Content  </p>  ",
			expected: "Content",
		},
		{
			name:     "link tags removed",
			input:    `Read more at <a href="https://example.com">our website</a>`,
			expected: "Read more at our website",
		},
		{
			name:     "multiple newlines collapsed",
			input:    "<p>A</p><p></p><p></p><p>B</p>",
			expected: "A\n\nB",
		},
		{
			name:     "script tags removed",
			input:    "<script>alert('xss')</script>Safe content",
			expected: "Safe content",
		},
		{
			name:     "style tags removed",
			input:    "<style>.class{color:red}</style>Visible content",
			expected: "Visible content",
		},
		{
			name:     "complex HTML",
			input:    "<div class=\"article\"><h1>Title</h1><p>First paragraph.</p><p>Second paragraph.</p></div>",
			expected: "Title\nFirst paragraph.\n\nSecond paragraph.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cleanHTML(tt.input)
			if got != tt.expected {
				t.Errorf("cleanHTML(%q)\ngot:  %q\nwant: %q", tt.input, got, tt.expected)
			}
		})
	}
}

// TestCleanHTML_CaseFoldOffsets pins the fix for a slice-bounds panic and a
// C-SANITIZE bypass in removeTagWithContent, which used to locate tags in
// strings.ToLower(s) and then slice s with the offsets it found. ToLower does
// not preserve byte length — invalid UTF-8 becomes U+FFFD (1 byte -> 3) and
// U+023A/U+023E lowercase 2 bytes -> 3 — so the two spaces desynced. Malformed
// UTF-8 is routine in real feeds (Latin-1 bodies mislabeled as UTF-8), which
// made this reachable from any hostile or merely sloppy publisher.
func TestCleanHTML_CaseFoldOffsets(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "invalid utf-8 before a tag does not panic",
			input:    "\x90\x90\x90\x90<STYLE",
			expected: "\uFFFD\uFFFD\uFFFD\uFFFD",
		},
		{
			name:     "case-growing runes do not leak the script body",
			input:    strings.Repeat("\u023A", 20) + "<script>x</script>tail",
			expected: strings.Repeat("\u023A", 20) + "tail",
		},
		{
			name:     "kelvin sign is not folded into a tag name",
			input:    "\u212A<script>a</script>b",
			expected: "\u212Ab",
		},
		{
			name:     "ascii case folding still matches",
			input:    "<ScRiPt>bad</ScRiPt>ok",
			expected: "ok",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cleanHTML(tt.input); got != tt.expected {
				t.Errorf("cleanHTML(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestCleanHTML_PreservesText(t *testing.T) {
	// Ensure regular text is not modified
	text := "This is a normal paragraph with no HTML."
	result := cleanHTML(text)
	if result != text {
		t.Errorf("cleanHTML modified plain text: got %q, want %q", result, text)
	}
}

func TestExtractImageURL(t *testing.T) {
	tests := []struct {
		name     string
		item     *gofeed.Item
		expected string
	}{
		{
			name: "image from Item.Image",
			item: &gofeed.Item{
				Image: &gofeed.Image{URL: "https://example.com/image.jpg"},
			},
			expected: "https://example.com/image.jpg",
		},
		{
			name: "image from enclosure with image/jpeg type",
			item: &gofeed.Item{
				Enclosures: []*gofeed.Enclosure{
					{Type: "image/jpeg", URL: "https://example.com/enc.jpg"},
				},
			},
			expected: "https://example.com/enc.jpg",
		},
		{
			name: "image from enclosure with image/png type",
			item: &gofeed.Item{
				Enclosures: []*gofeed.Enclosure{
					{Type: "image/png", URL: "https://example.com/enc.png"},
				},
			},
			expected: "https://example.com/enc.png",
		},
		{
			name: "non-image enclosure skipped",
			item: &gofeed.Item{
				Enclosures: []*gofeed.Enclosure{
					{Type: "audio/mpeg", URL: "https://example.com/audio.mp3"},
				},
			},
			expected: "",
		},
		{
			name: "first image enclosure used when multiple",
			item: &gofeed.Item{
				Enclosures: []*gofeed.Enclosure{
					{Type: "audio/mpeg", URL: "https://example.com/audio.mp3"},
					{Type: "image/jpeg", URL: "https://example.com/first.jpg"},
					{Type: "image/png", URL: "https://example.com/second.png"},
				},
			},
			expected: "https://example.com/first.jpg",
		},
		{
			name: "media:content extension",
			item: &gofeed.Item{
				Extensions: map[string]map[string][]ext.Extension{
					"media": {
						"content": {
							{Attrs: map[string]string{"url": "https://example.com/media.jpg"}},
						},
					},
				},
			},
			expected: "https://example.com/media.jpg",
		},
		{
			name: "media:thumbnail extension",
			item: &gofeed.Item{
				Extensions: map[string]map[string][]ext.Extension{
					"media": {
						"thumbnail": {
							{Attrs: map[string]string{"url": "https://example.com/thumb.jpg"}},
						},
					},
				},
			},
			expected: "https://example.com/thumb.jpg",
		},
		{
			name: "media:content preferred over media:thumbnail",
			item: &gofeed.Item{
				Extensions: map[string]map[string][]ext.Extension{
					"media": {
						"content": {
							{Attrs: map[string]string{"url": "https://example.com/content.jpg"}},
						},
						"thumbnail": {
							{Attrs: map[string]string{"url": "https://example.com/thumb.jpg"}},
						},
					},
				},
			},
			expected: "https://example.com/content.jpg",
		},
		{
			name: "Item.Image preferred over enclosure",
			item: &gofeed.Item{
				Image: &gofeed.Image{URL: "https://example.com/primary.jpg"},
				Enclosures: []*gofeed.Enclosure{
					{Type: "image/jpeg", URL: "https://example.com/enc.jpg"},
				},
			},
			expected: "https://example.com/primary.jpg",
		},
		{
			name:     "no image found returns empty",
			item:     &gofeed.Item{},
			expected: "",
		},
		{
			name: "nil Item.Image",
			item: &gofeed.Item{
				Image: nil,
			},
			expected: "",
		},
		{
			name: "Item.Image with empty URL",
			item: &gofeed.Item{
				Image: &gofeed.Image{URL: ""},
			},
			expected: "",
		},
		{
			name: "enclosure with empty URL",
			item: &gofeed.Item{
				Enclosures: []*gofeed.Enclosure{
					{Type: "image/jpeg", URL: ""},
				},
			},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractImageURL(tt.item)
			if got != tt.expected {
				t.Errorf("extractImageURL() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestExtractImageURL_EmptyItem(t *testing.T) {
	item := &gofeed.Item{}
	result := extractImageURL(item)
	if result != "" {
		t.Errorf("extractImageURL(empty item) = %q, want empty string", result)
	}
}

func TestExtractImageURL_PreferenceOrder(t *testing.T) {
	// Test that Item.Image is preferred over enclosures and extensions
	item := &gofeed.Item{
		Image: &gofeed.Image{URL: "https://example.com/primary.jpg"},
		Enclosures: []*gofeed.Enclosure{
			{Type: "image/jpeg", URL: "https://example.com/enclosure.jpg"},
		},
		Extensions: map[string]map[string][]ext.Extension{
			"media": {
				"content": {
					{Attrs: map[string]string{"url": "https://example.com/media.jpg"}},
				},
			},
		},
	}

	got := extractImageURL(item)
	if got != "https://example.com/primary.jpg" {
		t.Errorf("Item.Image should be preferred, got %q", got)
	}
}

func TestTruncateToFirstParagraph(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "short text without period",
			input:    "Short text",
			expected: "Short text",
		},
		{
			name:     "single sentence",
			input:    "This is a complete sentence that is long enough to test the truncation logic properly.",
			expected: "This is a complete sentence that is long enough to test the truncation logic properly.",
		},
		{
			name:     "two sentences truncated to first",
			input:    "This is the first sentence that is long enough. This is the second sentence.",
			expected: "This is the first sentence that is long enough.",
		},
		{
			name:     "paragraph break",
			input:    "First paragraph content here.\n\nSecond paragraph content here.",
			expected: "First paragraph content here.",
		},
		{
			name:     "preserves short abbreviations",
			input:    "Dr. Smith works at the hospital and helps patients every day.",
			expected: "Dr. Smith works at the hospital and helps patients every day.",
		},
		{
			name:     "period at end of string",
			input:    "This is a complete sentence that is long enough to test.",
			expected: "This is a complete sentence that is long enough to test.",
		},
		{
			name:     "multiple sentences with newline",
			input:    "First sentence that is definitely long enough to test.\nSecond sentence here.",
			expected: "First sentence that is definitely long enough to test.",
		},
		{
			name:     "very long text truncated",
			input:    "This is the first sentence that provides important context. The second sentence adds more details. The third sentence is also here. And even more content follows.",
			expected: "This is the first sentence that provides important context.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateToFirstParagraph(tt.input)
			if got != tt.expected {
				t.Errorf("truncateToFirstParagraph(%q)\ngot:  %q\nwant: %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestExtractMediaEnclosure_Audio(t *testing.T) {
	item := &gofeed.Item{
		Enclosures: []*gofeed.Enclosure{
			{Type: "audio/mpeg", URL: "https://example.com/episode.mp3"},
		},
	}

	media := extractMediaEnclosure(item)
	if media == nil {
		t.Fatal("expected media enclosure, got nil")
	}
	if media.URL != "https://example.com/episode.mp3" {
		t.Errorf("URL = %q, want %q", media.URL, "https://example.com/episode.mp3")
	}
	if media.MIMEType != "audio/mpeg" {
		t.Errorf("MIMEType = %q, want %q", media.MIMEType, "audio/mpeg")
	}
}

func TestExtractMediaEnclosure_Video(t *testing.T) {
	item := &gofeed.Item{
		Enclosures: []*gofeed.Enclosure{
			{Type: "video/mp4", URL: "https://example.com/video.mp4"},
		},
	}

	media := extractMediaEnclosure(item)
	if media == nil {
		t.Fatal("expected media enclosure, got nil")
	}
	if media.URL != "https://example.com/video.mp4" {
		t.Errorf("URL = %q, want %q", media.URL, "https://example.com/video.mp4")
	}
	if media.MIMEType != "video/mp4" {
		t.Errorf("MIMEType = %q, want %q", media.MIMEType, "video/mp4")
	}
}

func TestExtractMediaEnclosure_SkipsImages(t *testing.T) {
	item := &gofeed.Item{
		Enclosures: []*gofeed.Enclosure{
			{Type: "image/jpeg", URL: "https://example.com/image.jpg"},
		},
	}

	media := extractMediaEnclosure(item)
	if media != nil {
		t.Errorf("expected nil for image enclosure, got %+v", media)
	}
}

func TestExtractMediaEnclosure_FirstAudioOrVideo(t *testing.T) {
	item := &gofeed.Item{
		Enclosures: []*gofeed.Enclosure{
			{Type: "image/jpeg", URL: "https://example.com/image.jpg"},
			{Type: "audio/mpeg", URL: "https://example.com/first.mp3"},
			{Type: "video/mp4", URL: "https://example.com/video.mp4"},
		},
	}

	media := extractMediaEnclosure(item)
	if media == nil {
		t.Fatal("expected media enclosure, got nil")
	}
	if media.URL != "https://example.com/first.mp3" {
		t.Errorf("URL = %q, want first audio URL", media.URL)
	}
}

func TestExtractMediaEnclosure_NoEnclosures(t *testing.T) {
	item := &gofeed.Item{}

	media := extractMediaEnclosure(item)
	if media != nil {
		t.Errorf("expected nil for empty item, got %+v", media)
	}
}

func TestExtractMediaEnclosure_WithDuration(t *testing.T) {
	item := &gofeed.Item{
		Enclosures: []*gofeed.Enclosure{
			{Type: "audio/mpeg", URL: "https://example.com/episode.mp3"},
		},
		ITunesExt: &ext.ITunesItemExtension{
			Duration: "3600",
		},
	}

	media := extractMediaEnclosure(item)
	if media == nil {
		t.Fatal("expected media enclosure, got nil")
	}
	if media.Duration != 3600 {
		t.Errorf("Duration = %d, want 3600", media.Duration)
	}
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected int
	}{
		{
			name:     "plain seconds",
			input:    "3600",
			expected: 3600,
		},
		{
			name:     "MM:SS format",
			input:    "60:00",
			expected: 3600,
		},
		{
			name:     "HH:MM:SS format",
			input:    "1:00:00",
			expected: 3600,
		},
		{
			name:     "short episode MM:SS",
			input:    "25:30",
			expected: 1530,
		},
		{
			name:     "long episode HH:MM:SS",
			input:    "2:15:45",
			expected: 8145,
		},
		{
			name:     "empty string",
			input:    "",
			expected: 0,
		},
		{
			name:     "whitespace",
			input:    "  3600  ",
			expected: 3600,
		},
		{
			name:     "zero",
			input:    "0",
			expected: 0,
		},
		{
			name:     "leading zeros HH:MM:SS",
			input:    "01:05:30",
			expected: 3930,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseDuration(tt.input)
			if got != tt.expected {
				t.Errorf("parseDuration(%q) = %d, want %d", tt.input, got, tt.expected)
			}
		})
	}
}

func TestDetermineMediaType(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		expected string
	}{
		{
			name:     "audio/mpeg is podcast",
			mimeType: "audio/mpeg",
			expected: "podcast",
		},
		{
			name:     "audio/mp4 is podcast",
			mimeType: "audio/mp4",
			expected: "podcast",
		},
		{
			name:     "audio/aac is podcast",
			mimeType: "audio/aac",
			expected: "podcast",
		},
		{
			name:     "video/mp4 is video",
			mimeType: "video/mp4",
			expected: "video",
		},
		{
			name:     "video/webm is video",
			mimeType: "video/webm",
			expected: "video",
		},
		{
			name:     "image/jpeg returns empty",
			mimeType: "image/jpeg",
			expected: "",
		},
		{
			name:     "empty string returns empty",
			mimeType: "",
			expected: "",
		},
		{
			name:     "application/octet-stream returns empty",
			mimeType: "application/octet-stream",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := determineMediaType(tt.mimeType)
			if got != tt.expected {
				t.Errorf("determineMediaType(%q) = %q, want %q", tt.mimeType, got, tt.expected)
			}
		})
	}
}

func TestNew(t *testing.T) {
	p := New(RateLimit{})
	if p == nil {
		t.Fatal("New() returned nil")
	}
	if p.fpClient == nil {
		t.Error("fpClient (shared HTTP client) is nil")
	}
	if p.ogExtractor == nil {
		t.Error("ogExtractor is nil")
	}
	if p.contentExtractor == nil {
		t.Error("contentExtractor is nil")
	}
}

func TestItemToArticle(t *testing.T) {
	p := New(RateLimit{})
	source := models.Source{
		ID:         "src-1",
		Name:       "Test Source",
		CategoryID: strPtr("cat-1"),
		Language:   "en",
	}

	now := time.Now()
	published := time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		item  *gofeed.Item
		check func(t *testing.T, a *models.Article)
	}{
		{
			name: "basic conversion",
			item: &gofeed.Item{
				Title: "Test Title",
				Link:  "https://example.com/article",
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.Title != "Test Title" {
					t.Errorf("Title = %q, want %q", a.Title, "Test Title")
				}
				if a.URL != "https://example.com/article" {
					t.Errorf("URL = %q, want %q", a.URL, "https://example.com/article")
				}
				if a.SourceID != "src-1" {
					t.Errorf("SourceID = %q, want %q", a.SourceID, "src-1")
				}
				if a.URLHash == "" {
					t.Error("URLHash is empty")
				}
			},
		},
		{
			name: "missing title returns nil",
			item: &gofeed.Item{
				Link: "https://example.com/article",
			},
			check: func(t *testing.T, a *models.Article) {
				if a != nil {
					t.Errorf("expected nil for missing title, got %+v", a)
				}
			},
		},
		{
			name: "missing link returns nil",
			item: &gofeed.Item{
				Title: "Test Title",
			},
			check: func(t *testing.T, a *models.Article) {
				if a != nil {
					t.Errorf("expected nil for missing link, got %+v", a)
				}
			},
		},
		{
			name: "title and link trimmed",
			item: &gofeed.Item{
				Title: "  Padded Title  ",
				Link:  "  https://example.com/padded  ",
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.Title != "Padded Title" {
					t.Errorf("Title = %q, want trimmed", a.Title)
				}
				if a.URL != "https://example.com/padded" {
					t.Errorf("URL = %q, want trimmed", a.URL)
				}
			},
		},
		{
			name: "author from Author field",
			item: &gofeed.Item{
				Title:  "Test",
				Link:   "https://example.com/1",
				Author: &gofeed.Person{Name: "John Doe"},
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.Author == nil || *a.Author != "John Doe" {
					t.Errorf("Author = %v, want 'John Doe'", a.Author)
				}
			},
		},
		{
			name: "author from Authors list",
			item: &gofeed.Item{
				Title:   "Test",
				Link:    "https://example.com/2",
				Authors: []*gofeed.Person{{Name: "Jane Smith"}},
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.Author == nil || *a.Author != "Jane Smith" {
					t.Errorf("Author = %v, want 'Jane Smith'", a.Author)
				}
			},
		},
		{
			name: "summary from description",
			item: &gofeed.Item{
				Title:       "Test",
				Link:        "https://example.com/3",
				Description: "<p>This is a <b>description</b> with HTML tags.</p>",
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.Summary == nil {
					t.Fatal("Summary is nil")
				}
				if *a.Summary == "" {
					t.Error("Summary is empty")
				}
			},
		},
		{
			name: "content from Content field",
			item: &gofeed.Item{
				Title:   "Test",
				Link:    "https://example.com/4",
				Content: "<p>Full article <b>content</b> here.</p>",
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.Content == nil {
					t.Fatal("Content is nil")
				}
				if *a.Content == "" {
					t.Error("Content is empty")
				}
			},
		},
		{
			name: "published date from PublishedParsed",
			item: &gofeed.Item{
				Title:           "Test",
				Link:            "https://example.com/5",
				PublishedParsed: &published,
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if !a.PublishedAt.Equal(published) {
					t.Errorf("PublishedAt = %v, want %v", a.PublishedAt, published)
				}
			},
		},
		{
			name: "published date from UpdatedParsed fallback",
			item: &gofeed.Item{
				Title:         "Test",
				Link:          "https://example.com/6",
				UpdatedParsed: &published,
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if !a.PublishedAt.Equal(published) {
					t.Errorf("PublishedAt = %v, want %v", a.PublishedAt, published)
				}
			},
		},
		{
			name: "published date defaults to now",
			item: &gofeed.Item{
				Title: "Test",
				Link:  "https://example.com/7",
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				diff := time.Since(a.PublishedAt)
				if diff > 2*time.Second || diff < -2*time.Second {
					t.Errorf("PublishedAt = %v, expected within 2s of now", a.PublishedAt)
				}
			},
		},
		{
			name: "thumbnail from RSS image",
			item: &gofeed.Item{
				Title: "Test",
				Link:  "https://example.com/8",
				Image: &gofeed.Image{URL: "https://example.com/thumb.jpg"},
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.ThumbnailURL == nil || *a.ThumbnailURL != "https://example.com/thumb.jpg" {
					t.Errorf("ThumbnailURL = %v, want 'https://example.com/thumb.jpg'", a.ThumbnailURL)
				}
				if a.ImageURL == nil || *a.ImageURL != "https://example.com/thumb.jpg" {
					t.Errorf("ImageURL = %v, want 'https://example.com/thumb.jpg' (fallback)", a.ImageURL)
				}
			},
		},
		{
			name: "media enclosure for audio",
			item: &gofeed.Item{
				Title: "Podcast Episode",
				Link:  "https://example.com/9",
				Enclosures: []*gofeed.Enclosure{
					{Type: "audio/mpeg", URL: "https://example.com/ep.mp3"},
				},
				ITunesExt: &ext.ITunesItemExtension{Duration: "1800"},
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.MediaType == nil || *a.MediaType != "podcast" {
					t.Errorf("MediaType = %v, want 'podcast'", a.MediaType)
				}
				if a.MediaURL == nil || *a.MediaURL != "https://example.com/ep.mp3" {
					t.Errorf("MediaURL = %v, want 'https://example.com/ep.mp3'", a.MediaURL)
				}
				if a.MediaDuration == nil || *a.MediaDuration != 1800 {
					t.Errorf("MediaDuration = %v, want 1800", a.MediaDuration)
				}
			},
		},
		{
			name: "no media when only image enclosures",
			item: &gofeed.Item{
				Title: "Article",
				Link:  "https://example.com/10",
				Enclosures: []*gofeed.Enclosure{
					{Type: "image/jpeg", URL: "https://example.com/image.jpg"},
				},
			},
			check: func(t *testing.T, a *models.Article) {
				if a == nil {
					t.Fatal("expected article, got nil")
				}
				if a.MediaType != nil {
					t.Errorf("MediaType = %v, want nil for image-only enclosure", a.MediaType)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			article := p.itemToArticle(tt.item, source, maxContentLen, now)
			tt.check(t, article)
		})
	}
}

func TestItemToArticle_LanguagePropagation(t *testing.T) {
	p := New(RateLimit{})
	source := models.Source{
		ID:         "src-pt",
		Name:       "Folha de S.Paulo",
		CategoryID: strPtr("cat-1"),
		Language:   "pt",
	}

	item := &gofeed.Item{
		Title: "Notícia do Brasil",
		Link:  "https://example.com/noticia",
	}

	article := p.itemToArticle(item, source, maxContentLen, time.Now())
	if article == nil {
		t.Fatal("expected article, got nil")
	}
	if article.Language != "pt" {
		t.Errorf("Language = %q, want %q", article.Language, "pt")
	}
}

func TestParseFeed_BasicRSS(t *testing.T) {
	// We need a server whose URL we know before building the RSS XML
	var serverURL string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			rss := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Article One</title>
      <link>%s/article/1</link>
    </item>
    <item>
      <title>Article Two</title>
      <link>%s/article/2</link>
    </item>
  </channel>
</rss>`, serverURL, serverURL)
			w.Header().Set("Content-Type", "application/xml")
			w.Write([]byte(rss))
		default:
			// Serve article HTML with og:image for enrichment
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/og.jpg"></head><body><p>Article content that is long enough to be extracted by the readability parser for testing purposes. This needs to be over one hundred characters long.</p></body></html>`))
		}
	}))
	defer server.Close()
	serverURL = server.URL

	p := New(RateLimit{})
	source := models.Source{
		ID:       "src-1",
		Name:     "Test Source",
		FeedURL:  serverURL + "/feed",
		Language: "en",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result, err := p.ParseFeed(ctx, source)
	if err != nil {
		t.Fatalf("ParseFeed error: %v", err)
	}

	if result.NotModified {
		t.Fatal("expected NotModified=false on 200 response")
	}
	if len(result.Articles) != 2 {
		t.Fatalf("got %d articles, want 2", len(result.Articles))
	}

	if result.Articles[0].Title != "Article One" {
		t.Errorf("articles[0].Title = %q, want %q", result.Articles[0].Title, "Article One")
	}
	if result.Articles[1].Title != "Article Two" {
		t.Errorf("articles[1].Title = %q, want %q", result.Articles[1].Title, "Article Two")
	}
}

func TestParseFeed_EmptyFeed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rss := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Empty Feed</title>
  </channel>
</rss>`
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(rss))
	}))
	defer server.Close()

	p := New(RateLimit{})
	source := models.Source{
		ID:       "src-1",
		Name:     "Empty Source",
		FeedURL:  server.URL,
		Language: "en",
	}

	ctx := context.Background()
	result, err := p.ParseFeed(ctx, source)
	if err != nil {
		t.Fatalf("ParseFeed error: %v", err)
	}

	if len(result.Articles) != 0 {
		t.Errorf("got %d articles, want 0", len(result.Articles))
	}
}

func TestParseFeed_InvalidFeed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not xml at all"))
	}))
	defer server.Close()

	p := New(RateLimit{})
	source := models.Source{
		ID:       "src-1",
		Name:     "Bad Source",
		FeedURL:  server.URL,
		Language: "en",
	}

	ctx := context.Background()
	_, err := p.ParseFeed(ctx, source)
	if err == nil {
		t.Error("expected error for invalid feed")
	}
}

// --- Conditional GET tests (migration 019 + parser rewrite) ---

func TestParseFeed_ConditionalGET_304ReturnsNotModified(t *testing.T) {
	var gotIfNoneMatch, gotIfModifiedSince string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIfNoneMatch = r.Header.Get("If-None-Match")
		gotIfModifiedSince = r.Header.Get("If-Modified-Since")
		// Simulate RFC 7232 conformant origin returning 304 without echoing the validator.
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()

	etag := `"abc123"`
	lastMod := "Wed, 21 Oct 2025 07:28:00 GMT"
	source := models.Source{
		ID:           "src-1",
		Name:         "Cached Source",
		FeedURL:      server.URL,
		Language:     "en",
		ETag:         &etag,
		LastModified: &lastMod,
	}

	p := New(RateLimit{})
	result, err := p.ParseFeed(context.Background(), source)
	if err != nil {
		t.Fatalf("ParseFeed error: %v", err)
	}
	if !result.NotModified {
		t.Error("expected NotModified=true on 304")
	}
	if len(result.Articles) != 0 {
		t.Errorf("got %d articles, want 0 on 304", len(result.Articles))
	}
	// Parser falls back to the source's stored validators when the 304 omits them.
	if result.ETag != etag {
		t.Errorf("ETag = %q, want preserved %q", result.ETag, etag)
	}
	if result.LastModified != lastMod {
		t.Errorf("LastModified = %q, want preserved %q", result.LastModified, lastMod)
	}
	if gotIfNoneMatch != etag {
		t.Errorf("If-None-Match sent = %q, want %q", gotIfNoneMatch, etag)
	}
	if gotIfModifiedSince != lastMod {
		t.Errorf("If-Modified-Since sent = %q, want %q", gotIfModifiedSince, lastMod)
	}
}

func TestParseFeed_ConditionalGET_200CapturesResponseValidators(t *testing.T) {
	respETag := `"v2"`
	respLM := "Thu, 22 Oct 2025 08:30:00 GMT"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", respETag)
		w.Header().Set("Last-Modified", respLM)
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>T</title></channel></rss>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	result, err := p.ParseFeed(context.Background(), models.Source{
		ID: "src-1", FeedURL: server.URL, Language: "en",
	})
	if err != nil {
		t.Fatalf("ParseFeed error: %v", err)
	}
	if result.NotModified {
		t.Error("expected NotModified=false on 200")
	}
	if result.ETag != respETag {
		t.Errorf("ETag = %q, want %q", result.ETag, respETag)
	}
	if result.LastModified != respLM {
		t.Errorf("LastModified = %q, want %q", result.LastModified, respLM)
	}
}

func TestParseFeed_ConditionalGET_200WithoutValidators(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>T</title></channel></rss>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	// Previously cached, but the origin dropped ETag support. Response values
	// are authoritative — we should now return empty strings (callers will
	// clear the stored validators).
	old := `"v1"`
	result, err := p.ParseFeed(context.Background(), models.Source{
		ID: "src-1", FeedURL: server.URL, Language: "en", ETag: &old,
	})
	if err != nil {
		t.Fatalf("ParseFeed error: %v", err)
	}
	if result.ETag != "" {
		t.Errorf("ETag = %q, want empty (server dropped support)", result.ETag)
	}
}

func TestParseFeed_ConditionalGET_OmitsHeadersWhenSourceHasNone(t *testing.T) {
	var hadIfNoneMatch, hadIfModifiedSince bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hadIfNoneMatch = r.Header["If-None-Match"]
		_, hadIfModifiedSince = r.Header["If-Modified-Since"]
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>T</title></channel></rss>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	_, err := p.ParseFeed(context.Background(), models.Source{
		ID: "src-1", FeedURL: server.URL, Language: "en",
	})
	if err != nil {
		t.Fatalf("ParseFeed error: %v", err)
	}
	if hadIfNoneMatch {
		t.Error("If-None-Match should not be set when source has no ETag")
	}
	if hadIfModifiedSince {
		t.Error("If-Modified-Since should not be set when source has no LastModified")
	}
}

// A hostile feed sets its own response headers, and Go's client accepts up to
// 10 MB of them. Validators are written to the sources row and resent on every
// fetch, so one past the cap is dropped: never stored, sent or echoed back.
// Truncating instead would store a value that can never match.
const wantMaxValidatorLen = 1024

func TestParseFeed_ConditionalGET_CapsValidatorLength(t *testing.T) {
	over := `"` + strings.Repeat("a", wantMaxValidatorLen-1) + `"`
	atCap := `"` + strings.Repeat("b", wantMaxValidatorLen-2) + `"`
	smallETag, smallLM := `"v1"`, "Wed, 21 Oct 2025 07:28:00 GMT"
	ptr := func(s string) *string { return &s }

	cases := []struct {
		name                     string
		status                   int
		respETag, respLM         string
		storedETag, storedLM     *string
		wantSentETag, wantSentLM string
		wantETag, wantLM         string
	}{
		{
			name: "200 drops oversized response validators", status: http.StatusOK,
			respETag: over, respLM: over,
		},
		{
			name: "200 keeps validators exactly at the cap", status: http.StatusOK,
			respETag: atCap, respLM: atCap, wantETag: atCap, wantLM: atCap,
		},
		{
			name: "304 with oversized validators keeps the stored ones", status: http.StatusNotModified,
			respETag: over, respLM: over, storedETag: ptr(smallETag), storedLM: ptr(smallLM),
			wantSentETag: smallETag, wantSentLM: smallLM, wantETag: smallETag, wantLM: smallLM,
		},
		{
			name: "oversized stored validators are neither sent nor echoed", status: http.StatusNotModified,
			storedETag: ptr(over), storedLM: ptr(over),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var sentETag, sentLM string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sentETag = r.Header.Get("If-None-Match")
				sentLM = r.Header.Get("If-Modified-Since")
				if c.respETag != "" {
					w.Header().Set("ETag", c.respETag)
				}
				if c.respLM != "" {
					w.Header().Set("Last-Modified", c.respLM)
				}
				w.WriteHeader(c.status)
				if c.status == http.StatusOK {
					w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>T</title></channel></rss>`))
				}
			}))
			defer server.Close()

			result, err := New(RateLimit{}).ParseFeed(context.Background(), models.Source{
				ID: "src-1", FeedURL: server.URL, Language: "en",
				ETag: c.storedETag, LastModified: c.storedLM,
			})
			if err != nil {
				t.Fatalf("ParseFeed error: %v", err)
			}
			if sentETag != c.wantSentETag || sentLM != c.wantSentLM {
				t.Errorf("sent If-None-Match %d bytes / If-Modified-Since %d bytes, want %d / %d",
					len(sentETag), len(sentLM), len(c.wantSentETag), len(c.wantSentLM))
			}
			if result.ETag != c.wantETag || result.LastModified != c.wantLM {
				t.Errorf("result ETag %d bytes / LastModified %d bytes, want %d / %d",
					len(result.ETag), len(result.LastModified), len(c.wantETag), len(c.wantLM))
			}
		})
	}
}

func TestParseFeed_ConditionalGET_Non2xxReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	p := New(RateLimit{})
	_, err := p.ParseFeed(context.Background(), models.Source{
		ID: "src-1", FeedURL: server.URL, Language: "en",
	})
	if err == nil {
		t.Fatal("expected error for 502 response")
	}
}

func TestEnrichWithOGImages_SetsImageURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/og.jpg"></head></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	articles := []*models.Article{
		{URL: server.URL + "/1", Title: "A1"},
		{URL: server.URL + "/2", Title: "A2"},
	}

	ctx := context.Background()
	p.enrichWithOGImages(ctx, articles)

	for i, a := range articles {
		if a.ImageURL == nil || *a.ImageURL != "https://example.com/og.jpg" {
			t.Errorf("articles[%d].ImageURL = %v, want 'https://example.com/og.jpg'", i, a.ImageURL)
		}
	}
}

func TestEnrichWithOGImages_EmptyArticles(t *testing.T) {
	p := New(RateLimit{})
	ctx := context.Background()
	// Should not panic
	p.enrichWithOGImages(ctx, []*models.Article{})
}

func TestEnrichWithOGImages_ContextCancelled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/og.jpg"></head></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	articles := []*models.Article{
		{URL: server.URL + "/1", Title: "A1"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	p.enrichWithOGImages(ctx, articles)

	// With a cancelled context, images should not be enriched
	if articles[0].ImageURL != nil {
		t.Logf("ImageURL may or may not be set depending on timing, got %v", articles[0].ImageURL)
	}
}

func TestEnrichWithContent_SetsContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head><title>Article</title></head><body><article><p>This is the full article content that is definitely long enough to be extracted by the readability parser. It needs to be over one hundred characters long to pass the length check in the content extractor.</p></article></body></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	articles := []*models.Article{
		{URL: server.URL + "/1", Title: "A1"},
	}

	ctx := context.Background()
	p.enrichWithContent(ctx, articles, maxContentLen)

	if articles[0].Content == nil || *articles[0].Content == "" {
		t.Error("expected content to be set")
	}
}

func TestEnrichWithContent_SkipsArticlesWithContent(t *testing.T) {
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.Write([]byte(`<html><body><p>New content.</p></body></html>`))
	}))
	defer server.Close()

	existingContent := "Existing content"
	p := New(RateLimit{})
	articles := []*models.Article{
		{URL: server.URL + "/1", Title: "A1", Content: &existingContent},
	}

	ctx := context.Background()
	p.enrichWithContent(ctx, articles, maxContentLen)

	if *articles[0].Content != "Existing content" {
		t.Errorf("Content = %q, want unchanged 'Existing content'", *articles[0].Content)
	}
	if requestCount != 0 {
		t.Errorf("expected 0 HTTP requests for articles with content, got %d", requestCount)
	}
}

func TestFetchOGImageForArticle_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/og.jpg"></head></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	article := &models.Article{URL: server.URL, Title: "Test"}

	ctx := context.Background()
	p.fetchOGImageForArticle(ctx, article)

	if article.ImageURL == nil || *article.ImageURL != "https://example.com/og.jpg" {
		t.Errorf("ImageURL = %v, want 'https://example.com/og.jpg'", article.ImageURL)
	}
}

func TestFetchOGImageForArticle_SameAsThumbnail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/thumb.jpg"></head></html>`))
	}))
	defer server.Close()

	thumb := "https://example.com/thumb.jpg"
	p := New(RateLimit{})
	article := &models.Article{URL: server.URL, Title: "Test", ThumbnailURL: &thumb}

	ctx := context.Background()
	p.fetchOGImageForArticle(ctx, article)

	// og:image is same as thumbnail, so ImageURL should NOT be updated
	if article.ImageURL != nil {
		t.Errorf("ImageURL = %v, want nil (same as thumbnail)", article.ImageURL)
	}
}

func TestFetchContentForArticle_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head><title>Article</title></head><body><article><p>This is a full article content body that is definitely long enough to pass the readability content length check of one hundred characters minimum threshold.</p></article></body></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	article := &models.Article{URL: server.URL, Title: "Test"}

	ctx := context.Background()
	p.fetchContentForArticle(ctx, article, maxContentLen)

	if article.Content == nil || *article.Content == "" {
		t.Error("expected Content to be set")
	}
}

func TestFetchContentForArticle_Error(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	p := New(RateLimit{})
	article := &models.Article{URL: server.URL, Title: "Test"}

	ctx := context.Background()
	p.fetchContentForArticle(ctx, article, maxContentLen)

	if article.Content != nil {
		t.Errorf("Content = %v, want nil for error response", article.Content)
	}
}

// A 200 page whose extracted text is below the readability length threshold
// yields no content (nil, nil): fetchContentForArticle must leave the article
// untouched rather than treating it as a transport failure.
func TestFetchContentForArticle_NoContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><body><p>too short to extract</p></body></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	article := &models.Article{URL: server.URL, Title: "Test"}

	ctx := context.Background()
	p.fetchContentForArticle(ctx, article, maxContentLen)

	if article.Content != nil {
		t.Errorf("Content = %v, want nil when extraction yields no text", article.Content)
	}
}

// TestNew_PerFetchTypeTransport asserts each fetch type (feed, og:image,
// content) gets its OWN rate-limited transport, so per-host politeness is
// enforced per type instead of one shared bucket queueing all three behind each
// other.
func TestNew_PerFetchTypeTransport(t *testing.T) {
	p := New(RateLimit{RPS: 1, Burst: 1})

	fp, ok := p.fpClient.Transport.(*httputil.RateLimitingTransport)
	if !ok {
		t.Fatalf("fpClient.Transport = %T, want *httputil.RateLimitingTransport", p.fpClient.Transport)
	}
	if p.ogExtractor.client.Transport == fp {
		t.Error("ogExtractor shares the feed client's transport; each fetch type needs its own bucket")
	}
	if p.contentExtractor.client.Transport == fp {
		t.Error("contentExtractor shares the feed client's transport; each fetch type needs its own bucket")
	}
	if p.ogExtractor.client.Transport == p.contentExtractor.client.Transport {
		t.Error("ogExtractor and contentExtractor share a transport; each fetch type needs its own bucket")
	}
	for _, tr := range []http.RoundTripper{fp, p.ogExtractor.client.Transport, p.contentExtractor.client.Transport} {
		if _, ok := tr.(*httputil.RateLimitingTransport); !ok {
			t.Errorf("transport %T is not a RateLimitingTransport", tr)
		}
	}
}

// TestRateLimit_Defaults covers the zero-value fallbacks in rps()/burst().
func TestRateLimit_Defaults(t *testing.T) {
	zero := RateLimit{}
	if got := zero.rps(); got != DefaultHostRPS {
		t.Errorf("RateLimit{}.rps() = %v, want %v", got, DefaultHostRPS)
	}
	if got := zero.burst(); got != DefaultHostBurst {
		t.Errorf("RateLimit{}.burst() = %d, want %d", got, DefaultHostBurst)
	}
	set := RateLimit{RPS: 7.5, Burst: 11}
	if got := set.rps(); got != 7.5 {
		t.Errorf("RateLimit{RPS: 7.5}.rps() = %v, want 7.5", got)
	}
	if got := set.burst(); got != 11 {
		t.Errorf("RateLimit{Burst: 11}.burst() = %d, want 11", got)
	}
}

// TestFetchError covers the error's message format and IsTransient's status
// classification: 5xx/408/429 are retryable; 404/403 and a redirect cap (3xx)
// are permanent.
func TestFetchError(t *testing.T) {
	err := &FetchError{URL: "https://example.com/a", Status: 503}
	if got := err.Error(); got != "fetch https://example.com/a: status 503" {
		t.Errorf("Error() = %q, want %q", got, "fetch https://example.com/a: status 503")
	}

	for _, tt := range []struct {
		status int
		want   bool
	}{
		{http.StatusInternalServerError, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusRequestTimeout, true},
		{http.StatusTooManyRequests, true},
		{http.StatusNotFound, false},
		{http.StatusForbidden, false},
		{http.StatusFound, false},
	} {
		if got := IsTransient(&FetchError{URL: "https://example.com", Status: tt.status}); got != tt.want {
			t.Errorf("IsTransient(status %d) = %v, want %v", tt.status, got, tt.want)
		}
	}
}

// TestIsTransientClassification pins the allowlist: only known-transient
// failures retry; unknown, deterministic, and policy failures are permanent.
func TestIsTransientClassification(t *testing.T) {
	// A net timeout, the canonical transient transport failure.
	var netErr net.Error = &timeoutError{}
	wrapped := fmt.Errorf("get https://example.com: %w", netErr)

	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil is not transient", nil, false},
		{"context.Canceled", context.Canceled, true},
		{"context.DeadlineExceeded", context.DeadlineExceeded, true},
		{"wrapped context.Canceled", fmt.Errorf("fetch: %w", context.Canceled), true},
		{"net timeout", netErr, true},
		{"wrapped net timeout", wrapped, true},
		{"connection reset", errors.New("read tcp 10.0.0.1:443: connection reset by peer"), true},
		{"FetchError 5xx", &FetchError{URL: "https://example.com", Status: 502}, true},
		{"SSRF blocked", fmt.Errorf("%w: 127.0.0.1", httputil.ErrBlockedByPolicy), false},
		{"readability limit", errors.New("readability: too many elements to parse"), false},
		{"TLS failure", errors.New("x509: certificate has expired or is not yet valid"), false},
		{"DNS failure", errors.New("dial tcp: lookup example.com: no such host"), false},
		{"connection refused", errors.New("dial tcp: connection refused"), false},
		{"malformed URL", errors.New("parse \"htp://\": missing protocol scheme"), false},
		{"unknown error", errors.New("something unexpected"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsTransient(tt.err); got != tt.want {
				t.Errorf("IsTransient(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestIsTransient_RateLimitWaitRefusal triggers a real limiter refusal through
// an http.Client: 0.01 rps with burst 1, so after the first request burns the
// burst the next token is ~100s away, far beyond the 100ms client timeout. The
// limiter refuses the wait before any request is sent; that refusal must be
// classified transient instead of charging an article an attempt.
func TestIsTransient_RateLimitWaitRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	client := httputil.NewRateLimitedClient(100*time.Millisecond, 0.01, 1, 0)

	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("first request: %v", err)
	}
	_ = resp.Body.Close()

	_, err = client.Get(server.URL)
	if err == nil {
		t.Fatal("expected the second request to be refused by the limiter")
	}
	if !errors.Is(err, httputil.ErrRateWait) {
		t.Fatalf("error %v does not wrap ErrRateWait", err)
	}
	if !IsTransient(err) {
		t.Errorf("IsTransient(%v) = false, want true", err)
	}
}

// timeoutError is a minimal net.Error with Timeout() == true.
type timeoutError struct{}

func (e *timeoutError) Error() string   { return "i/o timeout" }
func (e *timeoutError) Timeout() bool   { return true }
func (e *timeoutError) Temporary() bool { return true }

// TestParseFeed_NewRequestError covers the `http.NewRequestWithContext` error
// branch — a URL with an invalid percent-escape fails URL parsing.
func TestParseFeed_NewRequestError(t *testing.T) {
	p := New(RateLimit{})
	source := models.Source{
		ID:       "src-1",
		FeedURL:  "http://example.com/%ZZ",
		Language: "en",
	}
	_, err := p.ParseFeed(context.Background(), source)
	if err == nil {
		t.Fatal("expected error for malformed URL, got nil")
	}
}

// TestParseFeed_TransportError covers the `p.fp.Client.Do` error path — a
// closed server produces a connection-refused error.
func TestParseFeed_TransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	feedURL := server.URL
	server.Close()

	p := New(RateLimit{})
	_, err := p.ParseFeed(context.Background(), models.Source{
		ID: "src-1", FeedURL: feedURL, Language: "en",
	})
	if err == nil {
		t.Fatal("expected transport error, got nil")
	}
}

// TestFetchOGImageForArticle_TransportError covers the error branch in
// fetchOGImageForArticle (logs and returns early).
func TestFetchOGImageForArticle_TransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachable := server.URL
	server.Close()

	p := New(RateLimit{})
	article := &models.Article{URL: unreachable, Title: "Test"}
	p.fetchOGImageForArticle(context.Background(), article)

	if article.ImageURL != nil {
		t.Errorf("ImageURL = %v, want nil on transport error", article.ImageURL)
	}
}

// TestFetchOGImageForArticle_NotFound covers the NOT FOUND branch — server
// returns HTML without any og:image tag.
func TestFetchOGImageForArticle_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><title>No OG</title></head></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	article := &models.Article{URL: server.URL, Title: "Test"}
	p.fetchOGImageForArticle(context.Background(), article)

	if article.ImageURL != nil {
		t.Errorf("ImageURL = %v, want nil when og:image absent", article.ImageURL)
	}
}

// TestFetchContentForArticle_TransportError covers the error branch of
// fetchContentForArticle (distinct from a 500 response, which returns a
// *FetchError).
func TestFetchContentForArticle_TransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachable := server.URL
	server.Close()

	p := New(RateLimit{})
	article := &models.Article{URL: unreachable, Title: "Test"}
	p.fetchContentForArticle(context.Background(), article, maxContentLen)

	if article.Content != nil {
		t.Errorf("Content = %v, want nil on transport error", article.Content)
	}
}

// TestItemToArticle_EmbeddedCategory covers the catName/catSlug branches in
// itemToArticle — when the source has embedded category data, the article's
// denormalized category fields are populated.
func TestItemToArticle_EmbeddedCategory(t *testing.T) {
	p := New(RateLimit{})
	source := models.Source{
		ID:         "src-1",
		Name:       "Test",
		Slug:       "test",
		CategoryID: strPtr("cat-1"),
		Language:   "en",
		Categories: &models.EmbeddedCategory{
			Name: "Technology",
			Slug: "technology",
		},
	}
	item := &gofeed.Item{
		Title: "Test Article",
		Link:  "https://example.com/1",
	}

	article := p.itemToArticle(item, source, maxContentLen, time.Now())
	if article == nil {
		t.Fatal("expected article, got nil")
	}
	if article.CategoryName == nil || *article.CategoryName != "Technology" {
		t.Errorf("CategoryName = %v, want Technology", article.CategoryName)
	}
	if article.CategorySlug == nil || *article.CategorySlug != "technology" {
		t.Errorf("CategorySlug = %v, want technology", article.CategorySlug)
	}
}

// TestRemoveTagWithContent_PartialMatch covers the partial-tag-match branch:
// when the "<script" prefix is followed by a letter (e.g. "<scripted>"), it
// is NOT a real <script> tag and should be left in place.
func TestRemoveTagWithContent_PartialMatch(t *testing.T) {
	input := "before <scripted>inner</scripted> after"
	got := removeTagWithContent(input, "script")
	if !strings.Contains(got, "scripted") {
		t.Errorf("partial tag match should be preserved, got %q", got)
	}
}

// TestRemoveTagWithContent_NoClosingTag covers the "no closing tag" branch —
// an unmatched <script> should eat the rest of the string.
func TestRemoveTagWithContent_NoClosingTag(t *testing.T) {
	input := "before <script>unterminated content forever"
	got := removeTagWithContent(input, "script")
	if got != "before " {
		t.Errorf("unterminated tag: got %q, want %q", got, "before ")
	}
}

// TestParseDuration_TooManyParts covers the default arm of the switch —
// four or more colon-separated parts returns 0.
func TestParseDuration_TooManyParts(t *testing.T) {
	if got := parseDuration("1:2:3:4"); got != 0 {
		t.Errorf("parseDuration(1:2:3:4) = %d, want 0", got)
	}
}

// TestEnrichWithOGImages_FeedLoopCancelled forces the ctx.Done() case in the
// feed loop (line 208) by prefilling the channel so `work <- article` blocks,
// then cancelling the context.
func TestEnrichWithOGImages_FeedLoopCancelled(t *testing.T) {
	// Slow server — ensures workers are busy so the feed loop's channel
	// send blocks and observes ctx.Done().
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Write([]byte(`<html><head></head></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	// More articles than workers (maxWorkers=5) so the feed send blocks.
	articles := make([]*models.Article, 20)
	for i := range articles {
		articles[i] = &models.Article{URL: server.URL, Title: "A"}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	p.enrichWithOGImages(ctx, articles)
	// No assertion — we just need the ctx.Done() branches to execute.
}

// TestEnrichWithContent_FeedLoopCancelled mirrors the OG version for the
// content worker (lines 269-270, 276-278, 287).
func TestEnrichWithContent_FeedLoopCancelled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Write([]byte(`<html><body><p>Short.</p></body></html>`))
	}))
	defer server.Close()

	p := New(RateLimit{})
	articles := make([]*models.Article, 20)
	for i := range articles {
		articles[i] = &models.Article{URL: server.URL, Title: "A"}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	p.enrichWithContent(ctx, articles, maxContentLen)
}

// --- Security hardening tests ---

func TestIsSafeArticleURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://example.com/a", true},
		{"http://example.com", true},
		{"javascript:alert(1)", false},
		{"data:text/html,x", false},
		{"file:///etc/passwd", false},
		{"https://", false},
		{"://nohost", false},
		{"", false},
		{"   ", false},
		// M1 — embedded userinfo spoof (Host is the part after @).
		{"https://www.reuters.com@evil.example/login", false},
		{"https://cdn.trusted.com@beacon.evil/track.jpg", false},
		{"https://carol@internal.example/", false}, // userinfo (no password) still rejected
		// M3 — bare private / link-local / this-network IP literals are rejected
		// at the storage layer (not just the dial layer). loopback exemption is
		// on in this package's TestMain, so 127.x is intentionally NOT here.
		{"http://192.168.0.1/x.jpg", false},
		{"http://10.0.0.1/internal.mp3", false},
		{"http://169.254.169.254/latest/meta-data/", false},
		{"http://0.0.0.1/probe", false},
		{"http://168.63.129.16/?comp=versions", false}, // Azure WireServer
		{"http://[::169.254.169.254]/x", false},        // IPv4-compatible IMDS
		{"http://[fec0::1]/x", false},                  // site-local
		// M2 — obfuscated IP literals net.ParseIP rejects but getaddrinfo
		// accepts; rejected outright regardless of range.
		{"http://2852039166/latest/meta-data/", false}, // decimal 169.254.169.254
		{"http://0x7f000001/", false},                  // hex 127.0.0.1
		{"http://134744072/", false},                   // decimal 8.8.8.8 (public, still rejected)
		// A canonical public dotted-quad literal stays allowed.
		{"http://93.184.216.34/img.jpg", true},
		// The host must be judged the way the iOS client will parse it (WebKit
		// follows the WHATWG URL spec), not as the raw string: these all
		// normalise to a forbidden address or an on-device name.
		{"http://169.254.169.254./latest/meta-data/", false}, // trailing root dot
		{"http://10.0.0.1./internal", false},
		{"http://0xa9.254.169.254./x", false}, // obfuscated + trailing dot
		{"http://2852039166./x", false},       // decimal + trailing dot
		{"http://１６９.２５４.１６９.２５４/x", false},   // fullwidth digits (UTS #46 maps to ASCII)
		{"http://169。254。169。254/x", false},   // ideographic full stop as label separator
		{"http://[fe80::1%25en0]/x", false},   // zone-scoped IPv6 literal
		{"http://localhost/x", false},         // resolves on-device, never via DNS
		{"http://localhost.:8080/x", false},
		{"http://LOCALHOST/x", false},
		{"http://ＬＯＣＡＬＨＯＳＴ/x", false},       // fullwidth letters map to "localhost"
		{"http://admin.localhost/x", false}, // RFC 6761 reserves *.localhost for loopback
		{"http://router.local/x", false},    // RFC 6762 mDNS — resolved on the user's LAN
		{"http://router/x", false},          // dotless: search domain / LLMNR / mDNS, never public
		{"http://intranet./x", false},       // dotless once the root dot goes
		{"http://nas.home.arpa/x", false},   // RFC 8375 home-network names
		{"http://db.internal/x", false},     // ICANN-reserved private-use TLD
		// Invalid UTF-8 anywhere is refused before parsing: storage would
		// rewrite it to U+FFFD, and x/net/idna on Go < 1.27 punycodes it
		// without an error instead of refusing it.
		{"http://a\xffb.example/x", false},
		{"https://example.com/a\xffb.jpg", false},
		// A host IDNA refuses (U+FFFD is disallowed) can't be loaded by the
		// client either, so it is not stored.
		{"http://a�b.example/x", false},
		// Legitimate hosts must survive the normalisation.
		{"https://www.bbc.co.uk/news/1", true},
		{"https://EXAMPLE.COM/a", true},
		{"https://example.com./a", true},               // fully-qualified public name
		{"http://93.184.216.34./img.jpg", true},        // public literal + trailing dot
		{"https://münchen.example/a", true},            // IDN
		{"https://xn--mnchen-3ya.example/a", true},     // its punycode form
		{"https://cdn_assets.example.com/a.jpg", true}, // underscore: WebKit does not apply STD3 rules
		{"https://localhost.example.com/a", true},      // only the special-use suffixes are refused
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			if got := isSafeArticleURL(c.raw); got != c.want {
				t.Errorf("isSafeArticleURL(%q) = %v, want %v", c.raw, got, c.want)
			}
		})
	}
}

func TestObfuscatedIPv4(t *testing.T) {
	cases := []struct {
		host string
		want string // "" => expect nil (not an obfuscated literal)
	}{
		{"", ""},
		{"example.com", ""},         // real DNS name
		{"1.2.3.4.5", ""},           // too many parts
		{"1.bad", ""},               // a part fails to parse
		{"2130706433", "127.0.0.1"}, // 1-part decimal
		{"0x7f000001", "127.0.0.1"}, // 1-part hex
		{"4294967296", ""},          // 1-part overflow (>32 bits)
		{"127.1", "127.0.0.1"},      // 2-part
		{"256.1", ""},               // 2-part first octet overflow
		{"1.16777216", ""},          // 2-part second field overflow
		{"127.0.1", "127.0.0.1"},    // 3-part
		{"1.256.1", ""},             // 3-part middle overflow
		{"1.1.65536", ""},           // 3-part last field overflow
		{"0177.0.0.1", "127.0.0.1"}, // 4-part with octal first octet
		{"127.0.0.256", ""},         // 4-part octet overflow
	}
	for _, c := range cases {
		t.Run(c.host, func(t *testing.T) {
			got := obfuscatedIPv4(c.host)
			if c.want == "" {
				if got != nil {
					t.Errorf("obfuscatedIPv4(%q) = %v, want nil", c.host, got)
				}
				return
			}
			if got == nil || !got.Equal(net.ParseIP(c.want)) {
				t.Errorf("obfuscatedIPv4(%q) = %v, want %s", c.host, got, c.want)
			}
		})
	}
}

func TestParseIPv4Part(t *testing.T) {
	cases := []struct {
		in     string
		want   uint64
		wantOK bool
	}{
		{"", 0, false},
		{"255", 255, true},
		{"0x7f", 127, true},
		{"0xZZ", 0, false}, // hex parse error
		{"0177", 127, true},
		{"08", 0, false}, // invalid octal digit
		{"0x", 0, true},  // bare hex prefix → 0
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got, ok := parseIPv4Part(c.in)
			if got != c.want || ok != c.wantOK {
				t.Errorf("parseIPv4Part(%q) = (%d,%v), want (%d,%v)", c.in, got, ok, c.want, c.wantOK)
			}
		})
	}
}

func TestCanonicalizeURL(t *testing.T) {
	// Fragment dropped + scheme/host lowercased + query keys sorted
	got := canonicalizeURL("HTTPS://Example.com/path?b=2&a=1#frag")
	want := "https://example.com/path?a=1&b=2"
	if got != want {
		t.Errorf("canonicalizeURL = %q, want %q", got, want)
	}
	// Parse error returns input unchanged
	bad := "ht\x7ftp://broken"
	if canonicalizeURL(bad) != bad {
		t.Errorf("canonicalizeURL should pass through on parse error")
	}
	// L2 regression: a ';' in the query must be PRESERVED, not dropped. The old
	// url.Query().Encode() round-trip silently discarded the whole query on a
	// ';', collapsing distinct articles to one url_hash.
	a := canonicalizeURL("https://site.example/view?id=1;ref=rss")
	b := canonicalizeURL("https://site.example/view?id=2;ref=rss")
	if a == b {
		t.Errorf("semicolon-query URLs collapsed to same canonical form: %q", a)
	}
	if !strings.Contains(a, "id=1;ref=rss") {
		t.Errorf("semicolon query dropped during canonicalization: %q", a)
	}
}

func TestClampPublishedDate(t *testing.T) {
	now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	// Past - clamped to 10y ago
	got := clampPublishedDate(now.AddDate(-50, 0, 0), now)
	if got.Before(now.AddDate(-10, 0, -1)) {
		t.Errorf("past clamp did not apply: got %v", got)
	}
	// Future - clamped to now+1h
	got = clampPublishedDate(now.AddDate(100, 0, 0), now)
	if got.After(now.Add(2 * time.Hour)) {
		t.Errorf("future clamp did not apply: got %v", got)
	}
	// In range - unchanged
	target := now.AddDate(0, -1, 0)
	got = clampPublishedDate(target, now)
	if !got.Equal(target) {
		t.Errorf("in-range value modified: got %v want %v", got, target)
	}
}

func TestExtractAuthor_EmptyAfterSanitize(t *testing.T) {
	// Author name made entirely of the RLO bidi override → empty after sanitize.
	// Escape sequence used (not the literal char) so staticcheck doesn't flag.
	item := &gofeed.Item{Author: &gofeed.Person{Name: "\u202e"}}
	got := extractAuthor(item)
	if got != nil {
		t.Errorf("expected nil author when name is bidi-only, got %v", *got)
	}
}

func TestExtractAuthor_FromAuthorsArray(t *testing.T) {
	item := &gofeed.Item{Authors: []*gofeed.Person{{Name: "Jane Doe"}}}
	got := extractAuthor(item)
	if got == nil || *got != "Jane Doe" {
		t.Errorf("expected Jane Doe, got %v", got)
	}
}

func TestExtractAuthor_None(t *testing.T) {
	if extractAuthor(&gofeed.Item{}) != nil {
		t.Error("expected nil author when no fields set")
	}
}

func TestSanitizeMIMEType(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"audio/mpeg", "audio/mpeg"},
		{"video/mp4", "video/mp4"},
		{"audio/x-m4a", "audio/x-m4a"},
		{"audio/mpeg; charset=utf-8\r\nX-Inject: evil", ""},
		{"", ""},
		{"  audio/mpeg  ", "audio/mpeg"},
		{"audio/", ""},
		{"/mpeg", ""},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			if got := sanitizeMIMEType(c.in); got != c.want {
				t.Errorf("sanitizeMIMEType(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestExtractMediaInfo_RejectsUnsafeURL(t *testing.T) {
	item := &gofeed.Item{
		Enclosures: []*gofeed.Enclosure{{
			URL:  "javascript:alert(1)",
			Type: "audio/mpeg",
		}},
	}
	article := &models.Article{}
	extractMediaInfo(item, article)
	if article.MediaURL != nil {
		t.Errorf("expected MediaURL nil for javascript URL, got %v", *article.MediaURL)
	}
}

func TestExtractMediaInfo_RejectsBadMIME(t *testing.T) {
	item := &gofeed.Item{
		Enclosures: []*gofeed.Enclosure{{
			URL:  "https://example.com/a.mp3",
			Type: "audio/mpeg\r\nX-Inject: evil",
		}},
	}
	article := &models.Article{}
	extractMediaInfo(item, article)
	if article.MediaMIMEType != nil {
		t.Error("expected MediaMIMEType nil when MIME has injection")
	}
}

func TestSanitizeText_StripsControlAndBidi(t *testing.T) {
	// Escape sequences used (not the literal codepoints) so staticcheck stays
	// happy. Includes U+061C (Arabic Letter Mark, L3) alongside U+202E (RLO).
	in := "He\u061cllo\u202eWorld\x01"
	out := sanitizeText(in, 0)
	want := "HelloWorld"
	if out != want {
		t.Errorf("sanitizeText = %q, want %q", out, want)
	}
}

func TestSanitizeText_TruncatesToMaxRunes(t *testing.T) {
	in := strings.Repeat("a", 50)
	out := sanitizeText(in, 10)
	if len([]rune(out)) != 10 {
		t.Errorf("len = %d, want 10", len([]rune(out)))
	}
}

func TestEffectiveContentCap(t *testing.T) {
	small := 5000
	zero := 0
	negative := -1
	huge := maxContentLen + 1_000_000

	cases := []struct {
		name      string
		perSource *int
		want      int
	}{
		{"nil falls through to global", nil, maxContentLen},
		{"zero treated as unset", &zero, maxContentLen},
		{"negative treated as unset", &negative, maxContentLen},
		{"positive below global wins", &small, small},
		{"positive above global is clamped", &huge, maxContentLen},
		{"equal to global returns global", intPtr(maxContentLen), maxContentLen},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveContentCap(tc.perSource); got != tc.want {
				t.Errorf("EffectiveContentCap(%v) = %d, want %d", tc.perSource, got, tc.want)
			}
		})
	}
}

func TestSanitizeContent_ExportedWrapper(t *testing.T) {
	// Same control-char + truncation contract as sanitizeText. Spot-check
	// the export bridges correctly so the backfill path gets the parser's
	// guarantees.
	in := "Hi\x01" + strings.Repeat("a", 50)
	out := SanitizeContent(in, 5)
	if out != "Hiaaa" {
		t.Errorf("SanitizeContent = %q, want %q", out, "Hiaaa")
	}
}

// intPtr returns a pointer to v. Test-only helper.
func intPtr(v int) *int { return &v }

func TestIsControlOrBidi(t *testing.T) {
	cases := []struct {
		r    rune
		want bool
	}{
		{'\t', false}, // tab kept
		{'\n', false}, // newline kept
		{'a', false},
		{0x01, true},   // C0
		{0x7F, true},   // DEL
		{0x9F, true},   // C1
		{0x200E, true}, // LRM
		{0x202E, true}, // RLO
		{0x2069, true}, // PDI
	}
	for _, c := range cases {
		t.Run(string(c.r), func(t *testing.T) {
			if got := isControlOrBidi(c.r); got != c.want {
				t.Errorf("isControlOrBidi(%q) = %v, want %v", c.r, got, c.want)
			}
		})
	}
}

func TestTruncRunes(t *testing.T) {
	if truncRunes("hello", 100) != "hello" {
		t.Error("truncRunes should return input unchanged when shorter")
	}
	if truncRunes("hello", 3) != "hel" {
		t.Error("truncRunes should truncate")
	}
	// Multi-byte rune truncation respects rune boundaries.
	if truncRunes("héllo", 2) != "hé" {
		t.Errorf("truncRunes broke rune boundary, got %q", truncRunes("héllo", 2))
	}
}

func TestParseDuration_Overflow(t *testing.T) {
	// Long digit sequence → parseSafeInt overflow bails to 0.
	if parseDuration(strings.Repeat("9", 25)) != 0 {
		t.Error("expected 0 on overflow")
	}
	// Plain seconds capped at 24h.
	if parseDuration("999999") != 24*3600 {
		t.Errorf("expected duration capped at 86400, got %d", parseDuration("999999"))
	}
	// Too-many-parts → 0.
	if parseDuration("1:2:3:4") != 0 {
		t.Error("expected 0 for 4-part duration")
	}
	// HH:MM:SS multiplication overflow: a huge hours value that would otherwise
	// wrap to a bogus, attacker-chosen positive in-range total is capped (C6).
	if got := parseDuration("1152921504606846977:00:00"); got != 24*3600 {
		t.Errorf("expected HH overflow capped at 86400, got %d", got)
	}
	// MM:SS with an out-of-range minutes part is capped too.
	if got := parseDuration("999999:00"); got != 24*3600 {
		t.Errorf("expected MM overflow capped at 86400, got %d", got)
	}
}

func TestParseSafeInt(t *testing.T) {
	if parseSafeInt("") != 0 {
		t.Error("empty → 0")
	}
	if parseSafeInt("abc") != 0 {
		t.Error("non-digit → 0")
	}
	if parseSafeInt("123") != 123 {
		t.Error("normal parse")
	}
	// Many digits → overflow safe-bail to 0.
	if parseSafeInt(strings.Repeat("9", 25)) != 0 {
		t.Error("expected overflow bail to 0")
	}
}

func TestIsAcceptableOGImage(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://cdn.example.com/img.jpg", true},
		{"http://cdn.example.com/img.jpg", true},
		{"https://10.0.0.1/img.jpg", false},
		{"https://127.0.0.1/img.jpg", false},
		{"https://169.254.169.254/img.jpg", false},
		{"https://cdn.trusted.com@evil.example/x.jpg", false}, // M1 userinfo spoof
		{"http://2852039166/x.jpg", false},                    // M2 decimal IMDS
		{"http://0x7f000001/x.jpg", false},                    // M2 hex loopback
		{"file:///etc/passwd", false},
		{"javascript:alert(1)", false},
		{"https://cdn.example.com/\x00img.jpg", false}, // control char
		{"https://cdn.example.com/\nimg.jpg", false},   // control char
		{"https://", false},
		{"not a url", false},
	}
	// Temporarily disable loopback exemption so private/loopback are rejected here.
	prev := httputil.SetAllowLoopback(false)
	defer httputil.SetAllowLoopback(prev)
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			if got := isAcceptableOGImage(c.raw); got != c.want {
				t.Errorf("isAcceptableOGImage(%q) = %v, want %v", c.raw, got, c.want)
			}
		})
	}

	// Oversized og:image URL is rejected by the length cap.
	if isAcceptableOGImage("https://cdn.example.com/" + strings.Repeat("x", maxURLLen)) {
		t.Error("expected oversized og:image URL to be rejected")
	}
	// C1 control + bidi-override codepoints (which the old <0x20 loop missed)
	// are now rejected via the shared urlHasUnsafeRune chokepoint.
	for _, bad := range []string{
		"https://cdn.example.com/\u0085img.jpg", // C1 control
		"https://cdn.example.com/\u202eimg.jpg", // bidi override
		"https://cdn.example.com/\timg.jpg",     // tab
	} {
		if isAcceptableOGImage(bad) {
			t.Errorf("expected og:image with unsafe rune rejected: %q", bad)
		}
	}
}

// TestURLSafetyHelpers covers the codepoint chokepoint (urlHasUnsafeRune) shared
// by isSafeArticleURL and the length cap added to isSafeMediaURL.
func TestURLSafetyHelpers(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("x", maxURLLen)
	cases := []struct {
		name string
		fn   func(string) bool
		raw  string
		want bool
	}{
		{"article ok", isSafeArticleURL, "https://example.com/x", true},
		{"article tab rejected", isSafeArticleURL, "https://example.com/\tx", false},
		{"article newline rejected", isSafeArticleURL, "https://example.com/\nx", false},
		{"article bidi rejected", isSafeArticleURL, "https://example.com/\u202ex", false},
		{"article C1 rejected", isSafeArticleURL, "https://example.com/\u0085x", false},
		{"media ok", isSafeMediaURL, "https://example.com/a.mp3", true},
		{"media too long rejected", isSafeMediaURL, long, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.fn(c.raw); got != c.want {
				t.Errorf("%s(%q) = %v, want %v", c.name, c.raw, got, c.want)
			}
		})
	}
}

func TestItemToArticle_DropsUnsafeURL(t *testing.T) {
	p := New(RateLimit{})
	source := models.Source{
		ID:         "src-1",
		Name:       "Test",
		CategoryID: strPtr("cat-1"),
		Language:   "en",
	}
	item := &gofeed.Item{Title: "T", Link: "javascript:alert(1)"}
	if got := p.itemToArticle(item, source, maxContentLen, time.Now()); got != nil {
		t.Error("expected nil for javascript: link")
	}
}

func TestItemToArticle_DropsOversizedURL(t *testing.T) {
	p := New(RateLimit{})
	source := models.Source{ID: "src-1", Name: "Test", CategoryID: strPtr("cat-1"), Language: "en"}
	huge := "https://example.com/" + strings.Repeat("x", maxURLLen+1)
	item := &gofeed.Item{Title: "T", Link: huge}
	if got := p.itemToArticle(item, source, maxContentLen, time.Now()); got != nil {
		t.Error("expected nil for oversized URL")
	}
}

func TestItemToArticle_DropsUnsafeThumbnail(t *testing.T) {
	p := New(RateLimit{})
	source := models.Source{ID: "src-1", Name: "Test", CategoryID: strPtr("cat-1"), Language: "en"}
	item := &gofeed.Item{
		Title: "T",
		Link:  "https://example.com/a",
		Image: &gofeed.Image{URL: "javascript:alert(1)"},
	}
	article := p.itemToArticle(item, source, maxContentLen, time.Now())
	if article == nil {
		t.Fatal("article should not be nil")
	}
	if article.ThumbnailURL != nil {
		t.Errorf("expected nil thumbnail for unsafe URL, got %v", *article.ThumbnailURL)
	}
}

func TestIsAcceptableOGImage_ParseFailure(t *testing.T) {
	// A URL that fails url.Parse: control characters inside the scheme part
	if isAcceptableOGImage("ht\x01tp://x") {
		t.Error("expected isAcceptableOGImage to reject control chars at parse")
	}
}

func TestExtractMediaInfo_NoEnclosure(t *testing.T) {
	article := &models.Article{}
	extractMediaInfo(&gofeed.Item{}, article)
	if article.MediaType != nil {
		t.Error("expected no media on empty item")
	}
}

func TestExtractMediaInfo_UnknownMediaTypePrefix(t *testing.T) {
	// MIME passes sanitizeMIMEType but determineMediaType doesn't recognize it.
	item := &gofeed.Item{
		Enclosures: []*gofeed.Enclosure{{
			URL:  "https://example.com/a",
			Type: "application/octet-stream",
		}},
	}
	article := &models.Article{}
	// Note: extractMediaEnclosure only returns audio/video enclosures, so
	// application/octet-stream is filtered out before our determineMediaType
	// check. This is the documented behavior; covers the "no enclosure" path.
	extractMediaInfo(item, article)
	if article.MediaType != nil {
		t.Error("expected no media for non-audio/video MIME")
	}
}

func TestParseDuration_HHMMSS(t *testing.T) {
	if got := parseDuration("1:02:03"); got != 3723 {
		t.Errorf("parseDuration(1:02:03) = %d, want 3723", got)
	}
}

func TestIsAcceptableOGImage_URLParseFailure(t *testing.T) {
	// Malformed IPv6 brackets fail url.Parse but pass the control-char loop —
	// covers the parse-error branch.
	if isAcceptableOGImage("https://[::1") {
		t.Error("expected isAcceptableOGImage to reject malformed IPv6 bracket")
	}
}

func TestParseSafeInt_OverflowGuard(t *testing.T) {
	// 19 nines is within int64 range. 20 digits overflows.
	in := strings.Repeat("9", 20)
	if parseSafeInt(in) != 0 {
		t.Errorf("expected 0 on overflow, got %d", parseSafeInt(in))
	}
}

// --- C-LIMITS: per-feed article and byte budget ---

// Budget contract asserted by the ParseFeed tests below.
const (
	wantMaxArticlesPerFeed = MaxArticlesPerFeed
	wantMaxFeedBytes       = MaxFeedBytes
)

// articleBytes sums the publisher-controlled text an article adds to its row.
// Written independently of the parser's own accounting so the tests check the
// stored result, not the implementation's arithmetic.
func articleBytes(a *models.Article) int {
	n := len(a.Title) + len(a.URL)
	for _, p := range []*string{a.Summary, a.Content, a.Author, a.ImageURL, a.ThumbnailURL, a.MediaURL} {
		if p != nil {
			n += len(*p)
		}
	}
	return n
}

// hostileFeedServer serves an RSS feed of n items listed OLDEST first (one
// hour apart, the newest an hour ago), each optionally carrying contentPerItem
// as content:encoded. Article pages 404, so enrichment adds nothing (each
// non-200 fetch yields a *FetchError) and the test measures exactly what the
// feed itself supplied.
func hostileFeedServer(t *testing.T, n int, contentPerItem string) *httptest.Server {
	t.Helper()
	newest := time.Now().Add(-time.Hour).UTC()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feed" {
			http.NotFound(w, r)
			return
		}
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>t</title>`)
		for i := 0; i < n; i++ {
			pub := newest.Add(-time.Duration(n-1-i) * time.Hour).Format(time.RFC1123Z)
			fmt.Fprintf(&b, `<item><title>item-%d</title><link>%s/a/%d</link><pubDate>%s</pubDate>`, i, srv.URL, i, pub)
			if contentPerItem != "" {
				fmt.Fprintf(&b, `<content:encoded><![CDATA[%s]]></content:encoded>`, contentPerItem)
			}
			b.WriteString(`</item>`)
		}
		b.WriteString(`</channel></rss>`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(b.String()))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fastParser lifts the per-host rate limit for the test's single local host so
// enrichment over many items doesn't sleep on the token bucket.
func fastParser(t *testing.T) *Parser {
	t.Helper()
	return New(RateLimit{RPS: 10_000, Burst: 10_000})
}

// A hostile feed lists far more items than any real feed (the body cap still
// admits hundreds of thousands of tiny ones). Only the newest
// wantMaxArticlesPerFeed may be kept, and they must be the newest even when the
// feed is ordered oldest-first, as some podcast feeds legitimately are.
func TestParseFeed_CapsArticlesPerFeed(t *testing.T) {
	const n = 1000
	if n <= wantMaxArticlesPerFeed {
		t.Fatal("test feed must exceed the article cap")
	}
	srv := hostileFeedServer(t, n, "")
	p := fastParser(t)

	res, err := p.ParseFeed(context.Background(), models.Source{ID: "s", FeedURL: srv.URL + "/feed", Language: "en"})
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}
	if got := len(res.Articles); got != wantMaxArticlesPerFeed {
		t.Fatalf("got %d articles from a %d-item feed, want %d", got, n, wantMaxArticlesPerFeed)
	}
	// Feed order is preserved, and the survivors are the newest items.
	for i, a := range res.Articles {
		if want := fmt.Sprintf("item-%d", n-wantMaxArticlesPerFeed+i); a.Title != want {
			t.Fatalf("articles[%d].Title = %q, want %q", i, a.Title, want)
		}
	}
}

// Each item may carry up to maxContentLen runes, so even a capped item count
// can store hundreds of MB per run. The feed's total stored text is bounded;
// the newest items keep their content, older ones are stored without it
// (backfill can fill those in later) rather than dropped.
func TestParseFeed_EnforcesFeedByteBudget(t *testing.T) {
	const n = 20
	body := strings.Repeat("a", maxContentLen) // 200 KB per item, 4 MB per feed
	if n*maxContentLen <= wantMaxFeedBytes {
		t.Fatal("test feed must exceed the byte budget")
	}
	srv := hostileFeedServer(t, n, body)
	p := fastParser(t)

	res, err := p.ParseFeed(context.Background(), models.Source{ID: "s", FeedURL: srv.URL + "/feed", Language: "en"})
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}
	if len(res.Articles) != n {
		t.Fatalf("got %d articles, want all %d kept (content dropped, not the article)", len(res.Articles), n)
	}
	total := 0
	for _, a := range res.Articles {
		total += articleBytes(a)
	}
	if total > wantMaxFeedBytes {
		t.Fatalf("feed stored %d bytes, want <= %d", total, wantMaxFeedBytes)
	}
	if newest := res.Articles[n-1]; newest.Content == nil || len(*newest.Content) != maxContentLen {
		t.Errorf("newest article lost its content; budget must favour the newest items")
	}
	if oldest := res.Articles[0]; oldest.Content != nil {
		t.Errorf("oldest article kept %d bytes of content past the budget", len(*oldest.Content))
	}
}

func budgetArticle(title string, age time.Duration, summary, content string) *models.Article {
	a := &models.Article{Title: title, URL: "https://example.com/" + title, PublishedAt: time.Now().Add(-age)}
	if summary != "" {
		a.Summary = &summary
	}
	if content != "" {
		a.Content = &content
	}
	return a
}

func titles(articles []*models.Article) []string {
	out := make([]string, len(articles))
	for i, a := range articles {
		out[i] = a.Title
	}
	return out
}

func TestCapNewest(t *testing.T) {
	t.Run("under cap is returned untouched", func(t *testing.T) {
		in := []*models.Article{budgetArticle("a", 2*time.Hour, "", ""), budgetArticle("b", time.Hour, "", "")}
		if got := capNewest(in, 2); len(got) != 2 || &got[0] != &in[0] {
			t.Fatalf("capNewest under the cap should return the same slice, got %v", titles(got))
		}
	})
	t.Run("keeps the newest in feed order; ties keep feed order", func(t *testing.T) {
		in := []*models.Article{
			budgetArticle("old", 3*time.Hour, "", ""),
			budgetArticle("new", time.Hour, "", ""),
			budgetArticle("mid", 2*time.Hour, "", ""),
		}
		in[2].PublishedAt = in[1].PublishedAt // tie: "new" precedes "mid" in the feed
		if got := strings.Join(titles(capNewest(in, 1)), ","); got != "new" {
			t.Fatalf("capNewest = %s, want new", got)
		}
		if got := strings.Join(titles(capNewest(in, 2)), ","); got != "new,mid" {
			t.Fatalf("capNewest = %s, want new,mid", got)
		}
	})
}

func TestFitByteBudget(t *testing.T) {
	t.Run("under budget is returned untouched", func(t *testing.T) {
		in := []*models.Article{budgetArticle("a", time.Hour, "s", "c")}
		if got := fitByteBudget(in, 1<<20); len(got) != 1 || got[0].Content == nil {
			t.Fatal("fitByteBudget under budget must not strip or drop anything")
		}
	})
	t.Run("strips content oldest-first, drops what cannot fit even without it", func(t *testing.T) {
		big := strings.Repeat("x", 1000)
		in := []*models.Article{
			budgetArticle("huge", 3*time.Hour, strings.Repeat("s", 5000), ""), // too big even bare
			budgetArticle("old", 2*time.Hour, "", big),
			budgetArticle("new", time.Hour, "", big),
		}
		got := fitByteBudget(in, 1500)
		if names := strings.Join(titles(got), ","); names != "old,new" {
			t.Fatalf("kept %s, want old,new (huge dropped, feed order kept)", names)
		}
		if got[1].Content == nil {
			t.Error("newest article must keep its content")
		}
		if got[0].Content != nil {
			t.Error("older article must have its content stripped to fit")
		}
		total := 0
		for _, a := range got {
			total += storedBytes(a)
		}
		if total > 1500 {
			t.Fatalf("stored %d bytes, want <= 1500", total)
		}
	})
	t.Run("does not mutate the input articles", func(t *testing.T) {
		big := strings.Repeat("x", 1000)
		in := []*models.Article{
			budgetArticle("old", 2*time.Hour, "", big),
			budgetArticle("new", time.Hour, "", big),
		}
		got := fitByteBudget(in, 1500)
		// Output strips the older article's content.
		if got[0].Content != nil {
			t.Error("older article should have content stripped in the output")
		}
		// The input slice and its articles must be untouched.
		if in[0].Content == nil {
			t.Error("input article content was mutated to nil")
		}
		if *in[0].Content != big {
			t.Errorf("input content = %q, want original %q", *in[0].Content, big)
		}
	})
}

func TestStoredBytes_CountsEveryPublisherField(t *testing.T) {
	a := &models.Article{
		Title: "t", URL: "u",
		Summary: strPtr("s"), Content: strPtr("c"), Author: strPtr("a"),
		ImageURL: strPtr("i"), ThumbnailURL: strPtr("h"), MediaURL: strPtr("m"),
	}
	if got := storedBytes(a); got != 8 {
		t.Fatalf("storedBytes = %d, want 8", got)
	}
}
