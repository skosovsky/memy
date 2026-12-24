package main

import (
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
)

const (
	operator      = "operator"
	providerFirst = "scripted/v1"
	deliveries    = "delivery"
)

// Text is an event of this application: a message of a delivery service client.
type Text struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
	Text     string `json:"text"`
}

func identify(t Text) Key { return Key{ID: t.ID, Revision: t.Revision} }

// Wish is a fact about the client.
type Wish struct {
	Topic  string `json:"topic"`
	Value  string `json:"value"`
	Except string `json:"except,omitempty"`
}

// Place is the reference to a message.
type Place struct {
	Session string `json:"session"`
	Message string `json:"message"`
}

type (
	suggestion = memy.Suggestion[Wish, Place]
	input      = Input[Text]
	worker     = Worker[Text, Wish, Place, string]
	extractor  = reference.ExtractorFunc[input, Wish, Place]
)

type host struct {
	engine  *memy.Engine[Wish, Place, string]
	journal *Journal[Text]
	policy  *reference.Policy[string]
	sources *reference.Registry[Place]
	clock   *reference.Clock
}

func newHost(store memy.Store, journal *Journal[Text], start time.Time) (host, error) {
	h := host{
		journal: journal,
		policy:  reference.NewPolicy(func(actor string) string { return actor }),
		sources: reference.NewRegistry(memy.JSONCodec[Place]{}),
		clock:   reference.NewClock(start),
	}
	engine, err := memy.New(memy.Config[Wish, Place, string]{
		Store:          store,
		Authority:      h.policy,
		Sources:        h.sources,
		Clock:          h.clock,
		Retention:      reference.Retain[Wish]{Version: "retention/v1"},
		PayloadCodec:   memy.JSONCodec[Wish]{},
		ReferenceCodec: memy.JSONCodec[Place]{},
	})
	h.engine = engine
	return h, err
}

func (h host) allow(scope memy.Scope) {
	h.policy.Grant(operator, scope, "rights/v1", memy.ActionRead, memy.ActionPropose,
		memy.ActionAccept, memy.ActionCommit, memy.ActionForget)
}

func (h host) worker(w Window, e extractor) worker {
	return worker{
		Journal: h.journal, Engine: h.engine, Authority: operator,
		Provider: providerFirst, Purpose: deliveries, Window: w, Extractor: e,
	}
}

func source(s Session, key Key) memy.Source[Place] {
	return memy.Source[Place]{
		ID: s.SourceID(key.ID), Revision: key.Revision, Reference: Place{Session: s.ID, Message: key.ID},
	}
}

func (h host) wish(s Session, w Wish, keys ...Key) suggestion {
	result := suggestion{Payload: w, Evidence: "the client's own words", ObservedAt: h.clock.Now()}
	for _, key := range keys {
		result.Sources = append(result.Sources, source(s, key))
	}
	return result
}
