//go:build !unix

package main

// runApp runs the app as a child process where origo cannot replace itself with it.
var runApp = runChild
