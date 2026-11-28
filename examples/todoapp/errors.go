package main

import (
	"net/http"

	"github.com/gowuwu/gowuwu/problem"
)

var (
	ErrUnauthenticated = problem.New(http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required")
	ErrOrgSuspended    = problem.New(http.StatusForbidden, "ORG_SUSPENDED", "Organization is suspended")
	ErrNotFound        = problem.New(http.StatusNotFound, "TODO_NOT_FOUND", "Todo not found")
	ErrNotTheOwner     = problem.New(http.StatusForbidden, "NOT_THE_OWNER", "Only the owner can change this todo")
	ErrBadCSV          = problem.New(http.StatusUnprocessableEntity, "BAD_CSV", "Invalid CSV")
	ErrBadSignature    = problem.New(http.StatusUnauthorized, "BAD_SIGNATURE", "Invalid webhook signature")
	ErrBadPayload      = problem.New(http.StatusUnprocessableEntity, "BAD_PAYLOAD", "Invalid webhook payload")

	ErrTooMany = problem.Typed[Quota](http.StatusTooManyRequests, "TOO_MANY_TODOS", "Too many todos")
)

type Quota struct {
	Max int `json:"max"`
}
