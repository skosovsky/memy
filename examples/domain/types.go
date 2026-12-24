package main

import (
	"context"

	"github.com/skosovsky/memy"
)

// Employee is the authenticated user of the application.
type Employee struct{ ID EmployeeID }

// EmployeeID identifies an employee of the support desk.
type EmployeeID int64

// Ticket is the reference to the source of a fact.
type Ticket struct {
	ID TicketID `json:"ticket"`
}

// TicketID identifies a support ticket.
type TicketID int64

// Claim is the business key. It names what a fact is about and is not a record
// ID: one claim can have several records during its life.
type Claim string

// Delay is a reply delay in minutes.
type Delay struct {
	Minutes int64 `json:"delay"`
}

// HourDelay is a reply delay in hours. Its bytes look exactly like Delay.
type HourDelay struct {
	Hours int64 `json:"delay"`
}

// Each codec names the meaning of the value, not only its JSON form. A stored
// record keeps this version and another version cannot read it.
type minutesCodec struct{ memy.JSONCodec[Delay] }

func (minutesCodec) Version() string { return "reply-delay-minutes/v1" }

type hoursCodec struct{ memy.JSONCodec[HourDelay] }

func (hoursCodec) Version() string { return "reply-delay-hours/v1" }

type ticketCodec struct{ memy.JSONCodec[Ticket] }

func (ticketCodec) Version() string { return "support-ticket/v1" }

// staff decides from a prepared local table. The engine asks it again inside a
// store transaction, so it must not call a network service or the same store.
type staff map[EmployeeID]string

func (s staff) Check(ctx context.Context, who Employee, access memy.Access) (memy.Decision, error) {
	if err := ctx.Err(); err != nil {
		return memy.Decision{}, err
	}
	name, known := s[who.ID]
	return memy.Decision{
		Allowed:       known && access.Purpose == supportPurpose,
		Actor:         name,
		PolicyVersion: "staff/v1",
		Scope:         access.Scope,
	}, nil
}
