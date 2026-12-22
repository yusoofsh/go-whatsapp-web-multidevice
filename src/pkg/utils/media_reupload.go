package utils

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/util/cbcutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
)

const (
	// mediaHMACLength matches whatsmeow: encrypted media ends with a 10-byte HMAC.
	mediaHMACLength = 10
	// aesBlockSize is the most PKCS#7 padding can add to the plaintext.
	aesBlockSize = 16
)

// ErrInvalidReuploadedMediaHMAC means neither the message's media key nor its
// plaintext hash vouches for the re-uploaded file, so it cannot be trusted.
var ErrInvalidReuploadedMediaHMAC = errors.New("re-uploaded media failed HMAC validation")

var errFileTooLarge = errors.New("file size exceeds the maximum download limit")

// ReuploadedMedia is a stored re-uploaded file plus the integrity metadata of
// the copy the phone actually uploaded, which can differ from the original.
type ReuploadedMedia struct {
	ExtractedMedia
	FileSHA256    []byte
	FileEncSHA256 []byte
	FileLength    uint64
	// Nonstandard marks a file that whatsmeow's own download cannot verify, so
	// its location must not replace the stored one.
	Nonstandard bool
}

// mediaDownloader is the part of whatsmeow's internals used to fetch media
// with the client's own hosts, HTTP client, proxy and headers.
type mediaDownloader interface {
	RefreshMediaConn(ctx context.Context, force bool) (*whatsmeow.MediaConn, error)
	DoMediaDownloadRequest(ctx context.Context, url string) (*http.Response, error)
}

// DownloadReuploadedMedia downloads media from the direct path the phone
// returned after a re-upload. The phone can re-upload a slightly different
// copy than the file first sent, which whatsmeow's Download rejects because
// the hashes no longer match the message. The file is instead authenticated
// with the HMAC derived from the message's media key, which only the message
// participants hold, or else with the original plaintext hash. Its own hashes
// are computed from the downloaded copy.
// The request goes through whatsmeow's media hosts and HTTP client, so
// WHATSAPP_PROXY and whatsmeow's request headers apply.
func DownloadReuploadedMedia(ctx context.Context, client *whatsmeow.Client, directPath string, mediaFile whatsmeow.DownloadableMessage, storageLocation string) (ReuploadedMedia, error) {
	if client == nil {
		return ReuploadedMedia{}, whatsmeow.ErrClientIsNil
	}
	return downloadReuploadedMedia(ctx, client.DangerousInternals(), directPath, mediaFile, storageLocation)
}

func downloadReuploadedMedia(ctx context.Context, downloader mediaDownloader, directPath string, mediaFile whatsmeow.DownloadableMessage, storageLocation string) (ReuploadedMedia, error) {
	if mediaFile == nil {
		return ReuploadedMedia{}, errors.New("media message is missing")
	}
	if !strings.HasPrefix(directPath, "/") || strings.HasPrefix(directPath, "//") {
		return ReuploadedMedia{}, fmt.Errorf("invalid media direct path: %q", directPath)
	}

	mediaType := whatsmeow.GetMediaType(mediaFile)
	encrypted, err := fetchEncryptedMedia(ctx, downloader, directPath, mediaFile.GetFileEncSHA256(), mediaType)
	if err != nil {
		if inlineType := inlineMediaType(ctx); inlineType != "" && errors.Is(err, errFileTooLarge) && config.WhatsappSettingMaxDownloadSize >= InlineMediaMaxBytes {
			return ReuploadedMedia{}, InlineMediaSizeError(inlineType, InlineMediaMaxBytes+1, true)
		}
		return ReuploadedMedia{}, err
	}
	// Hash before decrypting: cbcutil.Decrypt works in place on this buffer.
	fileEncSHA256 := sha256.Sum256(encrypted)

	data, nonstandard, err := decryptReuploadedMedia(encrypted, mediaFile, mediaType)
	if err != nil {
		if errors.Is(err, ErrInvalidReuploadedMediaHMAC) {
			err = fmt.Errorf("%w (%s)", err, describeReuploadedMedia(encrypted, fileEncSHA256[:], mediaFile, mediaType))
		}
		return ReuploadedMedia{}, err
	}
	if inlineType := inlineMediaType(ctx); inlineType != "" && len(data) > InlineMediaMaxBytes {
		return ReuploadedMedia{}, InlineMediaSizeError(inlineType, uint64(len(data)), false)
	}
	extracted, err := storeExtractedMedia(ctx, storageLocation, mediaFile, data)
	if err != nil {
		return ReuploadedMedia{}, err
	}

	fileSHA256 := sha256.Sum256(data)
	return ReuploadedMedia{
		ExtractedMedia: extracted,
		FileSHA256:     fileSHA256[:],
		FileEncSHA256:  fileEncSHA256[:],
		FileLength:     uint64(len(data)),
		Nonstandard:    nonstandard,
	}, nil
}

// fetchEncryptedMedia tries each host of the media connection, like
// whatsmeow's DownloadMediaWithPath, and returns the encrypted file.
func fetchEncryptedMedia(ctx context.Context, downloader mediaDownloader, directPath string, fileEncSHA256 []byte, mediaType whatsmeow.MediaType) ([]byte, error) {
	mediaConn, err := downloader.RefreshMediaConn(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("failed to refresh media connections: %w", err)
	}
	if mediaConn == nil || len(mediaConn.Hosts) == 0 {
		return nil, errors.New("no media hosts available")
	}

	query := reuploadedMediaQuery(directPath, fileEncSHA256, mediaType)
	var lastErr error
	for _, host := range mediaConn.Hosts {
		encrypted, err := fetchFromMediaHost(ctx, downloader, "https://"+host.Hostname+directPath+query)
		if err == nil {
			return encrypted, nil
		}
		lastErr = err
		if ctx.Err() != nil || isFinalMediaFetchError(err) {
			break
		}
	}
	return nil, fmt.Errorf("failed to fetch re-uploaded media: %w", lastErr)
}

func fetchFromMediaHost(ctx context.Context, downloader mediaDownloader, mediaURL string) ([]byte, error) {
	response, err := downloader.DoMediaDownloadRequest(ctx, mediaURL)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	maxEncryptedSize := downloadWireLimit(ctx, true)
	encrypted, err := io.ReadAll(io.LimitReader(response.Body, maxEncryptedSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(encrypted)) > maxEncryptedSize {
		return nil, errFileTooLarge
	}
	return encrypted, nil
}

// IsExpiredMediaError reports whether a download failed because the media is
// no longer on WhatsApp's servers (403, 404 or 410), which is the case the
// phone can fix by re-uploading the file.
func IsExpiredMediaError(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// isFinalMediaFetchError reports errors another host would not fix: the file
// is gone or too large.
func isFinalMediaFetchError(err error) bool {
	return errors.Is(err, errFileTooLarge) || IsExpiredMediaError(err)
}

// reuploadedMediaQuery appends the parameters whatsmeow adds to media
// download URLs: the stored ciphertext hash, the MMS type and the marker.
func reuploadedMediaQuery(directPath string, fileEncSHA256 []byte, mediaType whatsmeow.MediaType) string {
	separator := "&"
	if !strings.Contains(directPath, "?") {
		separator = "?"
	}
	return fmt.Sprintf("%shash=%s&mms-type=%s&__wa-mms=", separator,
		base64.URLEncoding.EncodeToString(fileEncSHA256), reuploadedMediaMMSType[mediaType])
}

// reuploadedMediaMMSType mirrors whatsmeow's media type to MMS type mapping
// for the media kinds GOWA downloads.
var reuploadedMediaMMSType = map[whatsmeow.MediaType]string{
	whatsmeow.MediaImage:    "image",
	whatsmeow.MediaAudio:    "audio",
	whatsmeow.MediaVideo:    "video",
	whatsmeow.MediaDocument: "document",
}

// reuploadedMediaKeyLabels are the key labels tried after the message's own.
// A client that reuses an earlier upload keeps the label of that upload.
var reuploadedMediaKeyLabels = []whatsmeow.MediaType{
	whatsmeow.MediaImage,
	whatsmeow.MediaVideo,
	whatsmeow.MediaAudio,
	whatsmeow.MediaDocument,
}

// decryptReuploadedMedia decrypts a re-uploaded file. A file is accepted only
// when one of two values from the end-to-end encrypted message vouches for it:
// the media key, through the HMAC under any known key label, or else the
// plaintext SHA-256, for an upload whose HMAC is absent or does not match.
// nonstandard is false only for the message's own label with a valid HMAC.
func decryptReuploadedMedia(encrypted []byte, mediaFile whatsmeow.DownloadableMessage, mediaType whatsmeow.MediaType) (data []byte, nonstandard bool, err error) {
	mediaKey := mediaFile.GetMediaKey()
	// A failed attempt leaves the buffer untouched: the HMAC is checked first.
	data, hmacErr := decryptAuthenticatedMedia(encrypted, mediaKey, mediaType)
	if !errors.Is(hmacErr, ErrInvalidReuploadedMediaHMAC) {
		return data, false, hmacErr
	}
	labels := []whatsmeow.MediaType{mediaType}
	for _, label := range reuploadedMediaKeyLabels {
		if label == mediaType {
			continue
		}
		labels = append(labels, label)
		data, err := decryptAuthenticatedMedia(encrypted, mediaKey, label)
		if !errors.Is(err, ErrInvalidReuploadedMediaHMAC) {
			return data, true, err
		}
	}

	wantSHA256 := mediaFile.GetFileSHA256()
	if len(wantSHA256) != sha256.Size {
		return nil, false, hmacErr
	}
	if sum := sha256.Sum256(encrypted); bytes.Equal(sum[:], wantSHA256) {
		return encrypted, true, nil
	}
	// Whatever follows the last whole AES block is not ciphertext.
	ciphertext := encrypted[:len(encrypted)-len(encrypted)%aesBlockSize]
	for _, label := range labels {
		if data := decryptMatchingPlaintext(ciphertext, mediaKey, wantSHA256, label); data != nil {
			return data, true, nil
		}
	}
	return nil, false, hmacErr
}

// decryptMatchingPlaintext returns the decrypted file only if its SHA-256 is
// the one in the original message, and nil otherwise.
func decryptMatchingPlaintext(ciphertext, mediaKey, wantSHA256 []byte, mediaType whatsmeow.MediaType) []byte {
	iv, cipherKey, _ := reuploadedMediaKeys(mediaKey, mediaType)
	// cbcutil.Decrypt works in place, and another label may still need the file.
	data, err := cbcutil.Decrypt(cipherKey, iv, bytes.Clone(ciphertext))
	if err != nil {
		return nil
	}
	if sum := sha256.Sum256(data); !bytes.Equal(sum[:], wantSHA256) {
		return nil
	}
	return data
}

// describeReuploadedMedia summarizes a rejected file for the error message. It
// holds sizes and comparisons only, never keys, hashes, paths or content.
func describeReuploadedMedia(encrypted, fileEncSHA256 []byte, mediaFile whatsmeow.DownloadableMessage, mediaType whatsmeow.MediaType) string {
	expected := "unknown"
	if sized, ok := mediaFile.(interface{ GetFileLength() uint64 }); ok && sized.GetFileLength() > 0 {
		padded := (sized.GetFileLength()/aesBlockSize + 1) * aesBlockSize
		expected = fmt.Sprint(padded + mediaHMACLength)
	}
	return fmt.Sprintf("type %s, received %d bytes, expected %s, %d after the last AES block, same encrypted file as the original: %t, content %s",
		reuploadedMediaMMSType[mediaType], len(encrypted), expected, len(encrypted)%aesBlockSize,
		bytes.Equal(fileEncSHA256, mediaFile.GetFileEncSHA256()), http.DetectContentType(encrypted))
}

// decryptAuthenticatedMedia validates the trailing HMAC and decrypts the file,
// without comparing it to the hashes recorded in the original message.
func decryptAuthenticatedMedia(encrypted, mediaKey []byte, mediaType whatsmeow.MediaType) ([]byte, error) {
	if len(mediaKey) == 0 {
		return nil, errors.New("media key is missing")
	}
	if len(encrypted) <= mediaHMACLength {
		return nil, whatsmeow.ErrTooShortFile
	}
	ciphertext, mac := encrypted[:len(encrypted)-mediaHMACLength], encrypted[len(encrypted)-mediaHMACLength:]
	iv, cipherKey, err := authenticatedMediaKeys(bytes.NewReader(ciphertext), mac, mediaKey, mediaType)
	if errors.Is(err, whatsmeow.ErrInvalidMediaHMAC) {
		return nil, ErrInvalidReuploadedMediaHMAC
	}
	if err != nil {
		return nil, err
	}

	data, err := cbcutil.Decrypt(cipherKey, iv, ciphertext)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt re-uploaded media: %w", err)
	}
	return data, nil
}

// authenticatedMediaKeys verifies the ciphertext before in-place decryption.
func authenticatedMediaKeys(ciphertext io.Reader, mac, mediaKey []byte, mediaType whatsmeow.MediaType) (iv, cipherKey []byte, err error) {
	iv, cipherKey, macKey := reuploadedMediaKeys(mediaKey, mediaType)
	h := hmac.New(sha256.New, macKey)
	h.Write(iv)
	if _, err = io.Copy(h, ciphertext); err != nil {
		return nil, nil, err
	}
	if !hmac.Equal(h.Sum(nil)[:mediaHMACLength], mac) {
		return nil, nil, whatsmeow.ErrInvalidMediaHMAC
	}
	return iv, cipherKey, nil
}

// reuploadedMediaKeys derives the file keys from the media key. mediaType is
// whatsmeow's HKDF info label, e.g. "WhatsApp Image Keys".
func reuploadedMediaKeys(mediaKey []byte, mediaType whatsmeow.MediaType) (iv, cipherKey, macKey []byte) {
	expanded := hkdfutil.SHA256(mediaKey, nil, []byte(mediaType), 112)
	return expanded[:16], expanded[16:48], expanded[48:80]
}
