package main

import "time"

type User struct{ ID, Org, Role string }

type Org struct {
	ID        string
	Plan      Plan
	Suspended bool
}

type Plan string

const (
	PlanFree Plan = "free"
	PlanPro  Plan = "pro"
)

func (p Plan) MaxTodos() int {
	if p == PlanPro {
		return 10_000
	}
	return 500
}

type Status string

const (
	StatusOpen Status = "open"
	StatusDone Status = "done"
)

type Todo struct {
	ID      string     `json:"id"`
	Org     string     `json:"-"`
	Owner   string     `json:"owner"`
	Title   string     `json:"title"`
	Note    string     `json:"note,omitempty"`
	Status  Status     `json:"status"`
	Due     *time.Time `json:"due,omitempty"`
	Created time.Time  `json:"created"`
	Closed  *time.Time `json:"closed,omitempty"`
}
