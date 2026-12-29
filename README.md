<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/header-dark.svg">
  <img src=".github/header-light.svg" alt="raknet" height="140">
</picture>

RakNet for Minecraft: Bedrock Edition, with low-level access for servers

[![License](https://img.shields.io/badge/license-noncommercial-orange)](LICENSE)
[![Discord](https://img.shields.io/discord/1568071670097518763?label=discord&logo=discord&logoColor=white&color=5865F2)](https://discord.gg/Fbmc69Gqr7)

</div>

```shell
go get github.com/helix-bedrock/raknet
```

```go
listener, err := raknet.Listen("0.0.0.0:19132")
if err != nil {
	return err
}
defer listener.Close()

for {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	go handle(conn)
}
```

Hooks can watch, change or drop every datagram, frame and packet. Part of
[Helix](https://github.com/helix-bedrock/helix); the API can still change.

## More

- [Every hook, with examples](docs/README.md)
- [Contributing](https://github.com/helix-bedrock/.github/blob/main/CONTRIBUTING.md) and [AI policy](https://github.com/helix-bedrock/.github/blob/main/AI_POLICY.md)

## License

Free for noncommercial use: run servers with it, even ones that make money, and sell your own plugins, but
never sell Helix itself. See [LICENSE](LICENSE), the [extra permissions](ADDITIONAL-PERMISSIONS.md) and
[NOTICE.md](NOTICE.md). Not an official Minecraft product; not approved by or associated with Mojang or
Microsoft.

Started from [go-raknet](https://github.com/Sandertv/go-raknet) by Sander ten Veldhuis (MIT). Thank you! See
[CREDITS.md](CREDITS.md).
