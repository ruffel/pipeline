module github.com/ruffel/pipeline

go 1.26.0

// Published before the API was ready to be kept: use a v0 release.
//
// v1.0.1 exists only to retract both. The go command reads retractions from
// the highest version alone, so v0.12.0, the next release, could not.
retract [v1.0.0, v1.0.1]

require github.com/stretchr/testify v1.12.1

require go.yaml.in/yaml/v3 v3.0.5 // indirect
