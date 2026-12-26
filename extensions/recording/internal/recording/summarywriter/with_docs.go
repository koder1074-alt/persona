package summarywriter

import (
	"time"

	"github.com/nwverse/persona-extensions/extensions/recording/internal/recording/docwriter"
	"github.com/nwverse/persona-extensions/extensions/recording/internal/recording/kbport"
)

// NewWithDocs is the writer of uploads and the writer of minutes and recaps over one store, connected: both go by the
// owner's zone, an upload that replaces a day's text repairs the recap made of the old one, and a final transcript has
// the minutes made again.
func NewWithDocs(store kbport.Store, model ModelCompleter, docOpts []docwriter.Option, opts ...Option) (*docwriter.Service, *Service) {
	s := New(store, model, opts...)
	return docwriter.New(store, append([]docwriter.Option{
		docwriter.WithZoneFrom(func() *time.Location { return s.owner().Zone }), docwriter.WithDayRepair(s.RepairDay),
		docwriter.WithMinutesRemake(remakeQuiet),
	}, docOpts...)...), s
}
