package mcp

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	mcpg "github.com/mark3labs/mcp-go/mcp"
)

// mediaSource prepares an upload or URL before dispatch. The caller owns the
// multipart storage until the send usecase returns, including scheduled sends.
func mediaSource(request mcpg.CallToolRequest, field string) (*string, *multipart.FileHeader, func(), error) {
	maxSize := config.WhatsappSettingMaxFileSize
	switch field {
	case "document":
		field = "file"
	case "audio":
		// Audio uses the document size limit.
	case "image", "sticker":
		maxSize = config.WhatsappSettingMaxImageSize
	case "video":
		maxSize = config.WhatsappSettingMaxVideoSize
	default:
		return nil, nil, nil, nil
	}
	urlKey := field + "_url"
	content := request.GetString("content_base64", "")
	if content == "" {
		value := request.GetString(urlKey, "")
		return &value, nil, nil, nil
	}
	if request.GetString(urlKey, "") != "" {
		return nil, nil, nil, fmt.Errorf("use either %s or content_base64, not both", urlKey)
	}

	data, err := decodeInlineContent(content, maxSize)
	if err != nil {
		return nil, nil, nil, err
	}
	// The usecase joins the name to its media folder, so keep only the base name.
	filename := filepath.Base(strings.ReplaceAll(strings.TrimSpace(request.GetString("filename", "")), "\\", "/"))
	if filename == "." || filename == ".." || filename == "/" {
		filename = field
	}
	contentType, err := inlineContentType(request.GetString("mime_type", ""), filename, field, data)
	if err != nil {
		return nil, nil, nil, err
	}
	// SendImage uses the filename extension to encode the thumbnail and compressed image.
	ext := strings.ToLower(filepath.Ext(filename))
	if field == "image" && ext != ".jpg" && ext != ".jpeg" && ext != ".png" {
		switch contentType {
		case "image/jpeg", "image/jpg":
			filename += ".jpg"
		case "image/png":
			filename += ".png"
		}
	}
	upload, cleanup, err := utils.NewMultipartFile(field, filename, contentType, bytes.NewReader(data))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to read content_base64: %w", err)
	}
	return nil, upload, cleanup, nil
}

// decodeInlineContent decodes base64 content, with or without padding or a
// data-URL prefix, and rejects content over maxSize bytes.
func decodeInlineContent(content string, maxSize int64) ([]byte, error) {
	if strings.HasPrefix(content, "data:") {
		metadata, payload, ok := strings.Cut(content, ",")
		if !ok || !strings.HasSuffix(strings.ToLower(metadata), ";base64") {
			return nil, fmt.Errorf("content_base64 data URL must specify base64")
		}
		content = payload
	}
	content = strings.Join(strings.Fields(content), "")
	if int64(base64.RawStdEncoding.DecodedLen(len(strings.TrimRight(content, "=")))) > maxSize {
		return nil, fmt.Errorf("content_base64 is larger than the %d byte limit", maxSize)
	}
	encoding := base64.RawStdEncoding
	if strings.HasSuffix(content, "=") {
		encoding = base64.StdEncoding
	}
	data, err := encoding.DecodeString(content)
	if err != nil {
		return nil, fmt.Errorf("content_base64 is not valid base64: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("content_base64 is empty")
	}
	return data, nil
}

// inlineContentType picks the MIME type send validation checks: the explicit
// mime_type, else the filename extension, else a sniff of the content.
func inlineContentType(explicit, filename, field string, data []byte) (string, error) {
	contentType := strings.TrimSpace(explicit)
	if contentType == "" {
		ext := strings.ToLower(filepath.Ext(filename))
		// System MIME databases return different aliases for these audio formats.
		if field == "audio" {
			switch ext {
			case ".m4a":
				return "audio/mp4", nil
			case ".aac":
				return "audio/aac", nil
			case ".flac":
				return "audio/flac", nil
			}
		}
		contentType = mime.TypeByExtension(ext)
	}
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.Contains(mediaType, "/") || strings.Contains(mediaType, "*") {
		return "", fmt.Errorf("mime_type must be a concrete media type such as application/pdf")
	}
	// Ogg audio sniffs as application/ogg, which audio validation does not list.
	if field == "audio" && mediaType == "application/ogg" {
		mediaType = "audio/ogg"
	}
	return mediaType, nil
}
