module deckdrd-smb

go 1.26

require (
	github.com/godbus/dbus/v5 v5.1.1-0.20230522191255-76236955d466
	github.com/sonroyaalmerol/go-smb-server v0.2.1-0.20260715123731-d07dc723a292
	golang.org/x/sys v0.47.0
)

replace github.com/sonroyaalmerol/go-smb-server => ./third_party/go-smb-server

require golang.org/x/crypto v0.54.0 // indirect
