module github.com/skosovsky/memy/integration/consumer

go 1.27.5

require (
	github.com/skosovsky/contexty v0.14.2
	github.com/skosovsky/memy v0.5.1
	github.com/skosovsky/ragy v0.11.1
	github.com/skosovsky/toolsy v0.22.2
	github.com/skosovsky/toolsy/toolkits/memory v0.22.2
	github.com/skosovsky/toolsy/toolkits/rag v0.22.2
)

require (
	github.com/google/jsonschema-go v0.4.4 // indirect
	github.com/mattn/go-sqlite3 v1.14.55 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/skosovsky/memy => ../..
