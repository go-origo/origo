package main

var tokens = map[string]User{
	"alice-token": {ID: "u1", Org: "acme", Role: "member"},
	"bob-token":   {ID: "u2", Org: "acme", Role: "member"},
	"vera-token":  {ID: "u3", Org: "acme", Role: "viewer"},
	"root-token":  {ID: "u4", Org: "acme", Role: "admin"},
	"tina-token":  {ID: "u5", Org: "tiny", Role: "member"},
	"gus-token":   {ID: "u6", Org: "gone", Role: "member"},
}

func verify(token string) (User, bool) {
	u, ok := tokens[token]
	return u, ok
}
