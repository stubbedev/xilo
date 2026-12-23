package server

import "net/http"

// Method halves of the patterns http.ServeMux matches.
const (
	onGet    = http.MethodGet + " "
	onPost   = http.MethodPost + " "
	onPut    = http.MethodPut + " "
	onPatch  = http.MethodPatch + " "
	onDelete = http.MethodDelete + " "
)

const appName = "xilo"
