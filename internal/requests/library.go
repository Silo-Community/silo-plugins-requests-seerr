package requests

import (
	"slices"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
)

func fits(files []*v1.LibraryFileFacts, uhd, anyResolution bool) bool {
	return slices.ContainsFunc(files, func(f *v1.LibraryFileFacts) bool { return anyResolution || (f.GetHeight() > 1440) == uhd })
}

func hasCopy(facts *v1.LibraryTitleFacts, media string, uhd, anyResolution bool) bool {
	if media == requestsystem.MediaMovie {
		return fits(facts.GetFiles(), uhd, anyResolution)
	}
	for _, season := range facts.GetSeasons() {
		if season.GetNumber() > 0 && slices.ContainsFunc(season.GetEpisodes(), func(e *v1.LibraryEpisodeFacts) bool { return fits(e.GetFiles(), uhd, anyResolution) }) {
			return true
		}
	}
	return false
}

// Require all aired episodes, or all dated episodes before the series premieres.
func available(facts *v1.LibraryTitleFacts, media string, uhd, anyResolution bool) bool {
	if media == requestsystem.MediaSeries && facts.GetEpisodeMetadataIncomplete() {
		return false
	}
	if !hasCopy(facts, media, uhd, anyResolution) {
		return false
	}
	aired, missingFuture := false, false
	today := time.Now().UTC().Format(time.DateOnly)
	for _, season := range facts.GetSeasons() {
		if season.GetNumber() <= 0 {
			continue
		}
		for _, ep := range season.GetEpisodes() {
			switch date := ep.GetAirDate(); {
			case date == "":
				continue
			case date > today:
				missingFuture = missingFuture || !fits(ep.GetFiles(), uhd, anyResolution)
			default:
				aired = true
				if !fits(ep.GetFiles(), uhd, anyResolution) {
					return false
				}
			}
		}
	}
	return aired || !missingFuture
}
