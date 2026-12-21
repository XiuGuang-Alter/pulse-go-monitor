package pulse

type desktopAlert struct {
	eventID   int64
	targetID  int64
	version   int64
	name      string
	recovered bool
}
