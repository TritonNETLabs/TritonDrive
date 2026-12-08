package httpapi

import (
	"bytes"
	"image"
	"image/png"
	"net/http"
	"testing"
)

// TestThumbnailRoute: a picture's thumbnail is a JPEG, for an
// administrator and for a share's users (ADR-0062).
func TestThumbnailRoute(t *testing.T) {
	e := volumeEnv(t)
	var pic bytes.Buffer
	png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 300, 100)))
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/photos"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/photos/a.png", pic.Bytes(), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/photos/notes.txt", []byte("words"), http.StatusCreated, nil)

	var body []byte
	e.call("GET", "/api/files/v/thumbnail?path=/photos/a.png", nil, http.StatusOK, &body)
	img, format, err := image.Decode(bytes.NewReader(body))
	if err != nil || format != "jpeg" || img.Bounds().Dx() != 256 {
		t.Fatalf("the thumbnail is %s, %v: %v", format, img.Bounds(), err)
	}
	var p problem
	e.call("GET", "/api/files/v/thumbnail?path=/photos/notes.txt", nil, http.StatusNotFound, &p)
	if p.Code != "no_thumbnail" {
		t.Errorf("a text file's thumbnail = %+v", p)
	}
	e.call("GET", "/api/files/v/thumbnail?path=/photos/nope.png", nil, http.StatusNotFound, nil)

	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "photos", "volume": "v", "path": "/photos",
		"access": []map[string]any{{"user": "bob", "writable": false}}}, http.StatusCreated, nil)
	bob := e.as("bob", "bob password")
	var mine []byte
	bob.call("GET", "/api/me/files/photos/thumbnail?path=/a.png", nil, http.StatusOK, &mine)
	if !bytes.Equal(mine, body) {
		t.Error("bob's thumbnail differs")
	}
}
