module github.com/ITG-Labs/sylph/services/agent

go 1.27.5

require (
	github.com/ITG-Labs/sylph v0.0.0
	google.golang.org/grpc v1.86.0
	google.golang.org/protobuf v1.36.12
)

require (
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261221170044-6871568f69e5 // indirect
)

replace github.com/ITG-Labs/sylph => ../..
