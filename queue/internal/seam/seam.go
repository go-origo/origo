// Package seam lets queuetest replace the storage of package queue.
package seam

// SetInsert sets the function that receives dispatched jobs instead of the database, a
// func(context.Context, queue.Dispatched) error, on a *queue.Config. Package queue
// defines it.
var SetInsert func(cfg, insert any)
