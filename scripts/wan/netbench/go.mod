module github.com/KeibiSoft/KeibiDrop/scripts/wan/netbench

go 1.26.11

require (
	github.com/KeibiSoft/KeibiDrop v0.0.0
	golang.org/x/net v0.63.0
	golang.org/x/sys v0.50.0
)

require (
	github.com/BurntSushi/toml v1.6.0 // indirect
	github.com/quic-go/quic-go v0.60.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261123191846-1e707ab9fbc2 // indirect
	google.golang.org/grpc v1.85.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace github.com/KeibiSoft/KeibiDrop => ../../..

replace github.com/quic-go/quic-go => github.com/KeibiSoft/quic-go v0.0.0-20260719194007-24ecf34ccaf9
