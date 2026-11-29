package main

import (
	"slices"

	"github.com/gowuwu/gowuwu/authz"
)

var (
	TodosRead  = authz.Perm("todos:read")
	TodosWrite = authz.Perm("todos:write")
	TodosAdmin = authz.Perm("todos:admin")
)

var roles = authz.Roles{
	"viewer": {TodosRead},
	"member": {TodosRead, TodosWrite},
	"admin":  {TodosRead, TodosWrite, TodosAdmin},
}

var (
	canUpdate = authz.Rule("update", authz.Require(isOwner, ErrNotTheOwner))
	canDelete = authz.Rule("delete", authz.Require(isOwnerOrAdmin, ErrNotTheOwner))
)

func isOwner(u User, t Todo) bool        { return t.Owner == u.ID }
func isOwnerOrAdmin(u User, t Todo) bool { return isOwner(u, t) || hasPerm(u.Role, TodosAdmin) }

func hasPerm(role string, perm authz.Permission) bool {
	return slices.Contains(roles[role], perm)
}
