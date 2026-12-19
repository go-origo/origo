package session

// OpenStore returns the store of the File driver at dir, or of Memory for "".
func OpenStore(dir string) Store {
	if dir == "" {
		return &memoryStore{records: map[string]Record{}}
	}
	return &fileStore{dir: dir}
}
