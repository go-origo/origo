package main

import "github.com/gowuwu/gowuwu/authz"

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
func isOwnerOrAdmin(u User, t Todo) bool { return isOwner(u, t) || u.Role == "admin" }
