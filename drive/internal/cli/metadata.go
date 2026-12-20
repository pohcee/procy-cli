package cli

import (
	"context"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

const usageMetadata = `Usage: $0 <client_name>
  Show metadata for the specified client as JSON.
  -h, --help  Show this help message.
`

func (a *app) metadata(ctx context.Context, args []string) error {
	if asked, err := a.helpAsked(args, "metadata", usageMetadata); asked {
		return err
	}
	if len(args) != 1 {
		return a.peopleUsage(a.out, "metadata", usageMetadata, false)
	}
	l, err := a.signIn(ctx)
	if err != nil {
		return err
	}
	id, err := l.ResolveClient(ctx, args[0])
	if err != nil {
		return err
	}
	list := "/vault?filter%5Bclient_id%5D=" + people.URI(id)
	items, err := l.GetObject(ctx, list)
	if err != nil {
		return err
	}
	// As $(...) of Bash, without newlines at the end
	text := func(v any) string { return strings.TrimRight(people.Raw(v), "\n") }
	all := &people.Object{}
	entries, ok := items.Get("data").([]any)
	if !ok && items.Get("data") != nil {
		return l.Unexpected(list)
	}
	for _, x := range entries {
		item, ok := x.(*people.Object)
		if !ok {
			return l.Unexpected(list)
		}
		endpoint := "/vault/" + people.URI(people.Raw(item.Get("id")))
		answer, err := l.GetObject(ctx, endpoint)
		if err != nil {
			return err
		}
		value := ""
		if v := people.Field(answer.Get("data"), "value"); v != nil {
			value = text(v)
		}
		all.Set(text(item.Get("key")), value)
	}
	a.say("%s", people.JSON(all))
	return nil
}
