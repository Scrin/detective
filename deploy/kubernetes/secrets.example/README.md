# The detective Secret

Detective reads each secret from a file under `/run/secrets`, as `base/detective.yaml` names them. Put each in a file of
its own, named as `detective.yaml` has it and kept out of version control, then create the Secret in Detective's
namespace from them:

```sh
kubectl create namespace detective
kubectl -n detective create secret generic detective \
  --from-file=postgres_password --from-file=metrics_password --from-file=grafana_token --from-file=llm_api_key
```

Add a `--from-file` for every other file `detective.yaml` names, such as a client certificate and key. To rotate one,
update the Secret: Detective reads the files again when they change, with no restart. Keep the real files out of
version control; a sealed or external secrets operator can make the same Secret.

`postgres_password` is also the database's password when `components/postgres` creates it.
