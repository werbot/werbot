package connectcli

import "os"

// ownedByMe is false on Windows: file owners are not read there, so Listen
// uses only a socket directory it creates itself.
var ownedByMe = func(os.FileInfo) bool { return false }
