package web

// Speech input. The dashboard records what is said into a message box and
// POSTs the audio to /api/transcribe. The daemon hands it to the
// speech-to-text service of [speech] in config.toml, any API like OpenAI's
// POST /audio/transcriptions, and answers with the text. A dashboard whose
// own machine has no service sends the audio to one that has, through
// /api/hosts/<id>/transcribe (/api/session tells which have one).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

const (
	// maxSpeech caps the audio of one transcription: 25 MB, as OpenAI's
	// API. The dashboard records 48 kbit/s, an hour in 22 MB.
	maxSpeech = 25 << 20
	// transcribeTimeout bounds one transcription, upload included.
	transcribeTimeout = 2 * time.Minute
)

// Speech is the speech-to-text service of this machine (config.SpeechConfig).
type Speech struct {
	// Endpoint is the base URL of an API like OpenAI's; "" for none.
	Endpoint string
	// Model is sent as the request's model; "" sends none.
	Model string
}

// speechFiles names the uploaded file after the audio's type: services
// like OpenAI's tell the format by the name. The dashboard sends what its
// browser records (WebM or MP4) and names the type in ?type= too, since a
// body forwarded from another machine loses its Content-Type. Other types
// go as WAV.
var speechFiles = map[string]string{
	"audio/wav": "speech.wav", "audio/x-wav": "speech.wav", "audio/wave": "speech.wav",
	"audio/webm": "speech.webm", "video/webm": "speech.webm",
	"audio/ogg": "speech.ogg",
	"audio/mp4": "speech.m4a", "audio/x-m4a": "speech.m4a", "audio/aac": "speech.m4a",
	"audio/mpeg": "speech.mp3",
	"audio/flac": "speech.flac",
}

// apiTranscribe serves POST /api/transcribe[?type=<audio type>]: the body
// is the audio, the reply {"text": "..."}.
func (s *Server) apiTranscribe(w http.ResponseWriter, r *http.Request) {
	sp := s.opts.Speech
	if sp.Endpoint == "" {
		writeError(w, http.StatusNotFound, "no speech service on this machine: set [speech] endpoint in config.toml")
		return
	}
	audio, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSpeech))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "recording too long (at most "+strconv.Itoa(maxSpeech>>20)+" MB)")
		} else {
			writeError(w, http.StatusBadRequest, "reading the audio failed: "+err.Error())
		}
		return
	}
	if len(audio) == 0 {
		writeError(w, http.StatusBadRequest, "no audio")
		return
	}
	kind := r.URL.Query().Get("type")
	if kind == "" {
		kind = r.Header.Get("Content-Type")
	}
	ctx, cancel := context.WithTimeout(r.Context(), transcribeTimeout)
	defer cancel()
	text, err := sp.transcribe(ctx, audio, kind)
	if err != nil {
		s.opts.Log.Warn("speech: transcription failed", "endpoint", sp.Endpoint, "err", err)
		writeError(w, http.StatusBadGateway, "speech service: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

// transcribe sends audio of type contentType to the service and returns
// the text.
func (sp Speech) transcribe(ctx context.Context, audio []byte, contentType string) (string, error) {
	kind, _, _ := mime.ParseMediaType(contentType)
	name, ok := speechFiles[kind]
	if !ok {
		kind, name = "audio/wav", "speech.wav"
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	head := make(textproto.MIMEHeader)
	head.Set("Content-Disposition", `form-data; name="file"; filename="`+name+`"`)
	head.Set("Content-Type", kind)
	part, err := mw.CreatePart(head)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(audio); err != nil {
		return "", err
	}
	if sp.Model != "" {
		if err := mw.WriteField("model", sp.Model); err != nil {
			return "", err
		}
	}
	if err := mw.WriteField("response_format", "json"); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(sp.Endpoint, "/")+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return "", err
	}
	var reply struct {
		Text   string          `json:"text"`
		Error  json.RawMessage `json:"error"`  // OpenAI: {"message": ...}
		Detail json.RawMessage `json:"detail"` // FastAPI's own errors
	}
	jsonErr := json.Unmarshal(data, &reply)
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", res.Status, replyMessage(reply.Error, reply.Detail))
	}
	if jsonErr != nil {
		return "", fmt.Errorf("unexpected reply: %w", jsonErr)
	}
	return strings.TrimSpace(reply.Text), nil
}

// replyMessage digs the message out of an error reply: {"message": ...} or
// a plain string, in either field.
func replyMessage(fields ...json.RawMessage) string {
	for _, f := range fields {
		var obj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(f, &obj) == nil && obj.Message != "" {
			return obj.Message
		}
		var str string
		if json.Unmarshal(f, &str) == nil && str != "" {
			return str
		}
	}
	return "no reason given"
}
