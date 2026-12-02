package tg

import (
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mymmrac/telego"

	"github.com/vsem-azamat/wa-tg-mirror/internal/bridge"
)

func TestSendAlbumUploadsEveryPart(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			if p.FileName() != "" {
				mu.Lock()
				bodies = append(bodies, string(b))
				mu.Unlock()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		msg := `{"message_id":%d,"date":0,"chat":{"id":1,"type":"private"}}`
		_, _ = io.WriteString(w, `{"ok":true,"result":[`+strings.Join([]string{
			strings.Replace(msg, "%d", "1", 1), strings.Replace(msg, "%d", "2", 1), strings.Replace(msg, "%d", "3", 1),
		}, ",")+`]}`)
	}))
	defer srv.Close()
	api, err := telego.NewBot("123:"+strings.Repeat("a", 35), telego.WithAPIServer(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	b := &Bot{api: api}
	ids, err := b.SendAlbum(t.Context(), []bridge.Outgoing{
		{Chat: 1, Kind: bridge.KindPhoto, Data: []byte("AAAA")},
		{Chat: 1, Kind: bridge.KindPhoto, Data: []byte("BBBB")},
		{Chat: 1, Kind: bridge.KindVideo, Data: []byte("CCCC"), MimeType: "video/mp4"},
	})
	if err != nil || !slices.Equal(ids, []int{1, 2, 3}) {
		t.Fatalf("ids %v, err %v", ids, err)
	}
	slices.Sort(bodies)
	if strings.Join(bodies, ",") != "AAAA,BBBB,CCCC" {
		t.Fatalf("uploaded %v", bodies)
	}
}
