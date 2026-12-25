package commands

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/botstats"
	"github.com/StrafeChat/equinox/internal/modules/endpoints"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/safego"
)

// A bot with an endpoint gets its interactions there and not on the gateway, connected or not.
// What it responds with is its first answer, checked like one given to POST
// /interactions/:id/callback; a response with no body says that one follows there.

// SetEndpoints reaches the bots that have one over HTTP.
func (s *Service) SetEndpoints(e *endpoints.Service) { s.endpoints = e }

// deliveryKind is what an interaction is called in the owner's list of deliveries.
func (u *Use) deliveryKind() string {
	switch u.Kind {
	case KindComponent:
		return endpoints.KindPress
	case KindForm:
		return endpoints.KindForm
	case KindAutocomplete:
		return endpoints.KindAutocomplete
	}
	return endpoints.KindCommand
}

// postTo hands a use to the bot's endpoint, off the request of whoever made it: they hear of
// the answer, or that there is none, as they do from any bot.
func (s *Service) postTo(e *endpoints.Endpoint, bot *auth.User, u *Use, event map[string]any) {
	safego.Go("commands", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		r := s.endpoints.Interact(ctx, e, event)
		switch {
		case r.Reached:
			s.countUse(ctx, bot, u)
		case u.Kind == KindCommand:
			s.stats.Add(bot.ID, botstats.KindMissed, u.FullName())
		}
		if r.Error == "" && len(r.Body) > 0 {
			if err := s.respondWith(ctx, bot, u, r.Body); err != nil {
				r.Refuse(answerError(err))
			}
		}
		d := &endpoints.Delivery{DeliveryID: u.InteractionID, Kind: u.deliveryKind()}
		if u.Command != nil {
			d.Name = u.FullName()
		}
		// Every key typed asks for completions: only those that fail are worth a line.
		if u.Kind != KindAutocomplete || r.Error != "" {
			s.endpoints.Record(ctx, e, d, r)
		}
		if r.Error != "" {
			s.noAnswer(ctx, u.InteractionID)
		}
	})
}

func (s *Service) respondWith(ctx context.Context, bot *auth.User, u *Use, body []byte) error {
	var in Callback
	err := json.Unmarshal(body, &in)
	switch {
	case errors.Is(err, messages.ErrInvalidEmbed), errors.Is(err, messages.ErrInvalidComponent):
		return err // says which field
	case err != nil:
		return refusal(http.StatusBadRequest, "invalid_answer", "the response is not the JSON of an answer")
	}
	_, err = s.Respond(ctx, bot, u.InteractionID, &in)
	return err
}

// answerError is what the bot's owner is told was wrong with an answer, as the callback route
// would have said it.
func answerError(err error) string {
	_, body := Refusal(err)
	msg, _ := body["error"].(string)
	if path, _ := body["path"].(string); path != "" {
		msg = path + ": " + msg
	}
	if code, _ := body["code"].(string); code != "" {
		msg = code + ": " + msg
	}
	return msg
}

// noAnswer tells the person that the bot said nothing usable, unless it did so another way
// meanwhile. It may still: the interaction stays open.
func (s *Service) noAnswer(ctx context.Context, interactionID int64) {
	i, err := s.store.GetInteraction(ctx, interactionID)
	if err == nil && i != nil && i.State == stateOpen {
		a := &Answer{Kind: AnswerFailed}
		if i.Kind == KindAutocomplete {
			a.Kind = AnswerChoices
		}
		err = s.tell(ctx, i, a)
	}
	if err != nil {
		logger.Err("commands", err, map[string]any{"interaction": id.Format(interactionID), "stage": "no answer"})
	}
}
