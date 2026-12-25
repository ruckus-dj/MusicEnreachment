package persistence

import "testing"

func TestValidArtistPhotoOriginalEnvelope(t *testing.T) {
	for _, test := range []struct {
		name string
		mime string
		data []byte
		want bool
	}{
		{name: "png", mime: "image/png", data: []byte("\x89PNG\r\n\x1a\n"), want: true},
		{name: "png truncated", mime: "image/png", data: []byte("\x89PNG"), want: false},
		{name: "jpeg", mime: "image/jpeg", data: []byte{0xff, 0xd8, 0xff, 0xe0}, want: true},
		{name: "jpeg truncated", mime: "image/jpeg", data: []byte{0xff, 0xd8}, want: false},
		{name: "webp", mime: "image/webp", data: []byte("RIFF\x00\x00\x00\x00WEBP"), want: true},
		{name: "webp wrong container", mime: "image/webp", data: []byte("RIFF\x00\x00\x00\x00WAVE"), want: false},
		{name: "webp truncated", mime: "image/webp", data: []byte("RIFF\x00\x00"), want: false},
		{name: "gif 87a", mime: "image/gif", data: []byte("GIF87a"), want: true},
		{name: "gif 89a", mime: "image/gif", data: []byte("GIF89a"), want: true},
		{name: "gif truncated", mime: "image/gif", data: []byte("GIF89"), want: false},
		{name: "unsupported", mime: "text/html", data: []byte("GIF89a"), want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := validArtistPhotoOriginalEnvelope(test.mime, test.data); got != test.want {
				t.Fatalf("validArtistPhotoOriginalEnvelope(%q, %d bytes) = %v, want %v",
					test.mime, len(test.data), got, test.want)
			}
		})
	}
}

func TestValidateLibraryArtistPhotoOriginal(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n")
	for _, test := range []struct {
		name     string
		data     []byte
		mime     string
		wantMIME string
		wantHas  bool
		wantErr  bool
	}{
		{name: "legacy fallback"},
		{name: "whitespace MIME fallback", mime: "  "},
		{name: "bytes without MIME", data: png, wantErr: true},
		{name: "MIME without bytes", mime: "image/png", wantErr: true},
		{name: "unsupported MIME", data: png, mime: "text/html", wantErr: true},
		{name: "corrupt envelope", data: []byte("not an image"), mime: "image/png", wantErr: true},
		{name: "oversized", data: make([]byte, MaxLibraryArtistPhotoOriginalBytes+1), mime: "image/png", wantErr: true},
		{name: "canonical MIME", data: png, mime: " IMAGE/PNG ", wantMIME: "image/png", wantHas: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mime, has, err := validateLibraryArtistPhotoOriginal(test.data, test.mime)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateLibraryArtistPhotoOriginal error = %v, wantErr %v", err, test.wantErr)
			}
			if mime != test.wantMIME || has != test.wantHas {
				t.Fatalf("validateLibraryArtistPhotoOriginal = (%q, %v), want (%q, %v)",
					mime, has, test.wantMIME, test.wantHas)
			}
			if test.wantErr {
				record := artistPhotoProviderRecord("",
					"https://upload.wikimedia.org/wikipedia/commons/thumb/a/ab/Photo.png/330px-Photo.png",
					"https://commons.wikimedia.org/wiki/File:Photo.png", "CC BY-SA 4.0")
				record.OriginalData, record.OriginalMIME = test.data, test.mime
				assertInvalidArtistPhotoSave(t, record)
			}
		})
	}
}
