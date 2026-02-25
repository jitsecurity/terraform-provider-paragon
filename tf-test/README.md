# Hands-on Testing

## To work locally with the provider

* modify `~/.terraformrc` on your home directory

```hcl
provider_installation {
  dev_overrides {
    "jitsecurity/paragon" = "/Users/me/dev/go/path/bin/"
  }
  direct {}
}
```