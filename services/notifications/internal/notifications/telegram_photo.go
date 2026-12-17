package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"strconv"
)

func (t *Telegram) sendPhoto(ctx context.Context, replyTo int64, filename, caption string, png []byte) error {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if form.WriteField("chat_id", strconv.FormatInt(t.chatID, 10)) != nil || form.WriteField("caption", caption) != nil {
		return errors.New("cannot build Telegram photo request")
	}
	if replyTo > 0 {
		reply, err := json.Marshal(struct {
			MessageID                int64 `json:"message_id"`
			AllowSendingWithoutReply bool  `json:"allow_sending_without_reply"`
		}{replyTo, true})
		if err != nil || form.WriteField("reply_parameters", string(reply)) != nil {
			return errors.New("cannot build Telegram photo reply")
		}
	}
	photo, err := form.CreateFormFile("photo", filename)
	if err != nil {
		return errors.New("cannot build Telegram photo attachment")
	}
	if _, err := photo.Write(png); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	resp, err := t.postWithContentType(ctx, "sendPhoto", form.FormDataContentType(), body.Bytes())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = t.confirmMessageDelivery(ctx, resp)
	return err
}
