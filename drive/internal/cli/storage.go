package cli

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

// The commands about cloud storage: copies of folders of devices to a Google Cloud Storage bucket, and cloud drives
// (a bucket as a drive of a device). They are set up on the website; these commands show them and start or stop copies.
// `procy storage drive` and `procy storage capabilities` are for the device's Procy client (storage_device.go).

const usageStorage = `Usage: NAME storage <command> [--json]

Cloud storage: copies of a device's folders or shared drives to a Google Cloud Storage bucket, and cloud drives (a
bucket that is a drive on a device). They are set up on the website (the device's Cloud storage tab) and run on the
device: the files go straight between the device and the bucket, never through Procy.

Commands:
  locations              The storage locations of the organization (buckets, and how devices reach them).
  list [DEVICE]          The copies and cloud drives, with their state; of one device if DEVICE is given.
  run COPY               Start a copy now, instead of at its next check.
  pause COPY             Stop a copy until it is resumed.
  resume COPY            Let a paused copy run again.
  continue COPY          Let a copy go on that is held because it would delete many files.

COPY is the id of a copy (see procy storage list).

Options:
  --json                 Print what the server answered, as JSON.
`

func (a *app) storage(ctx context.Context, p *params) error {
	var asJSON bool
	if err := a.options(p, map[string]*bool{"--json": &asJSON}); err != nil {
		return err
	}
	if len(p.words) == 0 {
		return errHelp
	}
	sub, words := p.words[0], p.words[1:]
	switch sub {
	case "locations":
		if len(words) != 0 {
			return people.Failf("procy storage locations takes no arguments.")
		}
		return a.storageLocations(ctx, asJSON)
	case "list":
		if len(words) > 1 {
			return people.Failf("procy storage list takes at most a device.")
		}
		device := ""
		if len(words) == 1 {
			device = words[0]
		}
		return a.storageList(ctx, device, asJSON)
	case "run", "pause", "resume", "continue":
		if len(words) != 1 || words[0] == "" {
			return people.Failf("Which copy? procy storage %s COPY (see procy storage list)", sub)
		}
		return a.storageAct(ctx, sub, words[0], asJSON)
	case "help":
		return errHelp
	}
	return people.Failf("Unknown command: procy storage %s (see procy help storage)", sub)
}

// storageRoute asks for an endpoint, and says so if the server has no cloud storage.
func (a *app) storageRoute(ctx context.Context, l *people.Login, method, endpoint string) (*people.Object, error) {
	answer, err := l.Raw(ctx, method, endpoint)
	if err != nil {
		return nil, err
	}
	if answer.RouteMissing() {
		return nil, people.Failf("%s has no cloud storage (it needs a newer Procy server).", l.Host)
	}
	if err := l.Check(endpoint, answer); err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(answer.Body))) == 0 {
		return &people.Object{}, nil
	}
	o, err := answer.Object()
	if err != nil {
		return nil, l.Unexpected(endpoint)
	}
	return o, nil
}

func (a *app) storageLocations(ctx context.Context, asJSON bool) error {
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	o, err := a.storageRoute(ctx, l, http.MethodGet, "/storage/locations")
	if err != nil {
		return err
	}
	list, _ := o.Get("data").([]any)
	if asJSON {
		a.say("%s", people.JSON(orEmpty(list)))
		return nil
	}
	if len(list) == 0 {
		a.note("No storage locations. An administrator adds them on the website: Settings, Cloud storage.")
		return nil
	}
	rows := [][]string{{"NAME", "BUCKET", "FOLDER", "ACCESS", "ID"}}
	for _, x := range list {
		rows = append(rows, printable(field(x, "name"), field(x, "bucket"), field(x, "prefix"), field(x, "access"), field(x, "id")))
	}
	a.printTable(rows)
	return nil
}

// storageItems are the copies and drives in an answer. The list of all (GET /storage) has data.copies and data.drives;
// a device's lists have data as a list.
func storageItems(data any) (copies, drives []any) {
	if list, ok := data.([]any); ok { // items that say what they are
		for _, x := range list {
			if kind := field(x, "kind"); kind == "drive" {
				drives = append(drives, x)
			} else {
				copies = append(copies, x)
			}
		}
		return copies, drives
	}
	copies, _ = people.Field(data, "copies").([]any)
	drives, _ = people.Field(data, "drives").([]any)
	return copies, drives
}

// storageAll returns all copies and drives, or those of one device.
func (a *app) storageAll(ctx context.Context, l *people.Login, device string) (copies, drives []any, _ error) {
	if device == "" {
		o, err := a.storageRoute(ctx, l, http.MethodGet, "/storage")
		if err != nil {
			return nil, nil, err
		}
		copies, drives = storageItems(o.Get("data"))
		return copies, drives, nil
	}
	id, err := l.ResolveClient(ctx, device)
	if err != nil {
		return nil, nil, err
	}
	base := "/clients/" + people.URI(id) + "/storage/"
	c, err := a.storageRoute(ctx, l, http.MethodGet, base+"copies")
	if err != nil {
		return nil, nil, err
	}
	d, err := a.storageRoute(ctx, l, http.MethodGet, base+"drives")
	if err != nil {
		return nil, nil, err
	}
	copies, _ = c.Get("data").([]any)
	drives, _ = d.Get("data").([]any)
	for _, x := range append(slices.Clone(copies), drives...) { // a device's items may not name it
		if o, ok := x.(*people.Object); ok && !o.Has("client_id") {
			o.Set("client_id", id)
		}
	}
	return copies, drives, nil
}

func (a *app) storageList(ctx context.Context, device string, asJSON bool) error {
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	copies, drives, err := a.storageAll(ctx, l, device)
	if err != nil {
		return err
	}
	if asJSON {
		all := &people.Object{}
		all.Set("copies", orEmpty(copies))
		all.Set("drives", orEmpty(drives))
		a.say("%s", people.JSON(all))
		return nil
	}
	if len(copies)+len(drives) == 0 {
		a.note("No copies or cloud drives. An administrator sets them up on the website, on a device's Cloud storage tab.")
		return nil
	}
	rows := [][]string{{"KIND", "DEVICE", "FROM", "TO", "STATE", "ID"}}
	for _, x := range copies {
		from, to := field(x, "source_path"), location(x)
		switch field(x, "direction") {
		case "download":
			from, to = to, from
		case "both":
			to = "⇄ " + to
		}
		rows = append(rows, printable("copy", deviceOf(x), from, to, storageState(x), field(x, "id")))
	}
	for _, x := range drives {
		rows = append(rows, printable("drive", deviceOf(x), location(x), field(x, "mount"), storageState(x), field(x, "id")))
	}
	a.printTable(rows)
	return nil
}

func (a *app) storageAct(ctx context.Context, action, copyID string, asJSON bool) error {
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	copies, _, err := a.storageAll(ctx, l, "")
	if err != nil {
		return err
	}
	client := ""
	for _, x := range copies {
		if field(x, "id") == copyID {
			client = field(x, "client_id")
		}
	}
	if client == "" {
		return people.Failf("There is no copy %s (see procy storage list).", copyID)
	}
	endpoint := "/clients/" + people.URI(client) + "/storage/copies/" + people.URI(copyID) + "/" + action
	o, err := a.storageRoute(ctx, l, http.MethodPost, endpoint)
	if err != nil {
		return err
	}
	if asJSON {
		data := o.Get("data")
		if data == nil {
			data = &people.Object{}
		}
		a.say("%s", people.JSON(data))
		return nil
	}
	done := map[string]string{"run": "will run now", "pause": "is paused", "resume": "runs again", "continue": "goes on"}[action]
	a.say("Copy %s %s.", people.Printable(copyID), done)
	return nil
}

func (a *app) printTable(rows [][]string) {
	for _, line := range table(rows) {
		a.say("%s", strings.TrimRight(line, " "))
	}
}

func orEmpty(list []any) []any {
	if list == nil {
		return []any{}
	}
	return list
}

// field is a value of an item as text; the first of the names that it has.
func field(x any, names ...string) string {
	for _, name := range names {
		if v := people.Field(x, name); v != nil {
			return people.Str(v)
		}
	}
	return ""
}

func printable(cells ...string) []string {
	for i := range cells {
		cells[i] = people.Printable(cells[i])
	}
	return cells
}

func deviceOf(x any) string {
	if name := field(x, "client_name", "device_name"); name != "" {
		return name
	}
	return field(x, "client_id")
}

// location is where in a bucket an item is: the location's name or bucket, and the folder in it.
func location(x any) string {
	name := field(x, "location_name")
	if name == "" {
		name = field(x, "location_id")
	}
	if prefix := strings.TrimSuffix(field(x, "prefix"), "/"); prefix != "" {
		return name + ":" + prefix
	}
	return name
}

// storageState is an item's state, with why a copy is held or what is left to do.
func storageState(x any) string {
	st := people.Field(x, "status")
	if st == nil {
		if paused := people.Field(x, "paused"); people.Truthy(paused) {
			return "paused"
		}
		return "unknown"
	}
	state := field(st, "state")
	if state == "" {
		state = "unknown"
	}
	// The device's own report is under "copy" or "drive" (server API, ItemStatus).
	cp, dr := people.Field(st, "copy"), people.Field(st, "drive")
	if why := field(cp, "held_reason"); why != "" {
		state += " (" + strings.ReplaceAll(why, "_", " ") + ")"
	}
	if n := field(cp, "pending_files"); n != "" && n != "0" {
		state += fmt.Sprintf(", %s files left", n)
	}
	if n := field(dr, "unsaved_files"); n != "" && n != "0" {
		state += fmt.Sprintf(", %s files to upload", n)
	}
	msg := field(st, "message")
	if msg == "" {
		msg = field(cp, "message")
	}
	if msg == "" {
		msg = field(dr, "message")
	}
	if msg != "" {
		state += ": " + msg
	}
	return state
}
