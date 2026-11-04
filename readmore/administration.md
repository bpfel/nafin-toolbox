# Administration

[← Back to README](../README.md)

The commands below assume the production compose files. On a Synology, run them
with `sudo`, as the `dc` there does; see
[Self-hosting on a Synology NAS](synology-selfhosting.md). For brevity, from the
repository folder:

```sh
dc() { docker compose -f docker-compose.yml -f docker-compose.prod.yml "$@"; }
```

## Admin accounts

The first account created on an instance is an administrator. Administrators are
service accounts: they see **Users**, **Audit**, **Upkeep** and **Profile**, and
have no vault, no budget and no recovery key. To use the app yourself, invite
yourself as a regular user.

**Administrators must use two-factor sign-in.** An administrator can reset anyone's
password and read the audit log, so a stolen password alone must not be enough. An
administrator without 2FA is asked to set it up at sign-in, and the server refuses
every administrative action until they have. Once it's on, it can't be turned off
from the app. The only exception is an instance without `ENCRYPTION_KEY`, where 2FA
can't be enabled at all. The API warns about that when it starts.

### An administrator who lost their authenticator

If the phone is gone, sign in with one of the recovery codes. If those are gone
too, remove the second factor in the database; the administrator is then asked to
set it up again at their next sign-in:

```sh
dc exec db psql -U finance -d finance -c "
  DELETE FROM totp_secrets WHERE user_id = (SELECT id FROM users WHERE email = 'admin@example.ch');
  DELETE FROM recovery_codes WHERE user_id = (SELECT id FROM users WHERE email = 'admin@example.ch');
  UPDATE users SET totp_enabled = FALSE WHERE email = 'admin@example.ch';"
```

Anyone with database access can do this, which is why database access must stay
with whoever runs the server.

Every regular user has an independent vault, so one user's password reset never
touches another's data.

## Users

Under **Users**, an administrator invites people by email, resends verification
links, resets passwords and deletes accounts. Deleting takes two steps, and the
last administrator cannot be deleted.

A person owns at most **ten households**; the eleventh is refused. A household is
stored on the server like a vault, and the limit keeps one account from filling the
disk everybody shares.

### A user who lost their authenticator

If they still have a recovery code, they sign in with that. Otherwise **Remove 2FA**
next to their name turns their second factor off, removes their passkeys, signs
them out everywhere and forgets their trusted devices. They sign in with their password again, and if the
instance requires two-factor, they are asked to set it up anew. It is recorded in the
audit log as `2fa_removed`.

Use it too for an account that has a second factor its owner did not set up: setting
one up needs the password, but a factor enrolled before that rule was added may not
be theirs. **Remove 2FA** is not offered for administrators, whose second factor is
what their powers rest on; see
[An administrator who lost their authenticator](#an-administrator-who-lost-their-authenticator).

## Password resets

A reset under **Users** gives a temporary password, shown once, which the user must
change at their next sign-in. **It stops working after three days**; the box says
when. Past that, reset again.

### An administrator's password

An administrator has no vault, so a reset has no consequences for data. Generate a
bcrypt hash and write it to the database:

```sh
docker run --rm python:3-alpine sh -c \
  "pip install -q bcrypt && python3 -c \"import bcrypt; print(bcrypt.hashpw(b'newpassword', bcrypt.gensalt()).decode())\""

dc exec db psql -U finance -d finance -c \
  "UPDATE users SET password_hash = '\$2b\$12\$YOUR_HASH_HERE' WHERE email = 'admin@example.ch';"
```

Escape each `$` in the hash as `\$` on the command line.

### A user who still has their recovery key

1. **Users** → the user → **Reset password**, and confirm.
2. Pass the temporary password on securely. The user must change it at the next
   sign-in.
3. The vault no longer opens with the new password; the user enters their recovery
   key and everything is there.

A reset also removes every passkey the user added, and ends the sessions started
with them: a reset answers "someone else may know this password", and whoever knew
it may have added a passkey of their own. The user adds theirs again once signed in.

### A user who has lost password and recovery key

Their data cannot be recovered — by design. Reset the password as above, then
delete the vault so a new one can be set up:

```sh
dc exec db psql -U finance -d finance -c "
  DELETE FROM user_vaults WHERE user_id = (SELECT id FROM users WHERE email = 'user@example.ch');
  UPDATE users SET encrypted_mek = NULL, recovery_key_hash = NULL, encrypted_mek_recovery = NULL
    WHERE email = 'user@example.ch';
  UPDATE passkeys SET encrypted_mek_prf = NULL
    WHERE user_id = (SELECT id FROM users WHERE email = 'user@example.ch');
"
```

At the next sign-in the user creates a new vault, with a new recovery key and a new
keypair.

**Households are not covered by this.** The user's copy of each household key was
sealed to their old keypair, and other members' devices pinned that keypair. No
procedure for bringing such a user back into a household has been worked out yet;
do not try it on a household member without one.

## Requiring two-factor for everyone

There is no button for this yet. Signed in as an administrator, with the session
cookie saved to `cookies.txt`:

```sh
curl -b cookies.txt -X POST https://finance.example.ch/api/auth/settings/require-2fa \
  -H 'Content-Type: application/json' -H 'Origin: https://finance.example.ch' \
  -d '{"require":true}'
```

Users without two-factor then see a mandatory setup screen at their next sign-in.
The server holds the rule too: until they have set it up, their session can do
nothing but set it up, change a password they were told to change, delete the
account or sign out; their budget opens once it is done. That includes sessions
opened before the setting was turned on. While it's on, nobody can turn their
two-factor off; the server refuses it, and Profile doesn't offer it. The
administrator sending this needs 2FA themselves.

## Sign-in lockouts

Failed sign-ins are limited per client, per account and per account from anywhere;
see [In case of an attack](under-attack.md#what-the-app-already-does-on-its-own).
**Audit** lists every lockout in force, with when it lifts. **Clear** lets that
address, client or account try again at once, and **Clear all** lifts every one.
Clearing is recorded in the audit log as `lockout_cleared`.

Someone who says "it keeps telling me too many attempts" is usually here. If their
address is listed with attempts from many places, somebody else is trying it, and
[In case of an attack](under-attack.md) is the page to read.

## Passkeys

Off by default. **Users** → **Sign-in** → **Allow passkeys** turns them on: the
sign-in screen then offers a passkey beside the password, and each person can add
their own in Profile. Nobody has to.

- A passkey is bound to the domain in `APP_URL`. If the instance may still move to
  another domain, leave passkeys off until it has: a move makes every passkey
  stop working, and everyone has to add theirs again. Passwords are unaffected.
- An `APP_URL` that is an IP address cannot carry passkeys at all; the switch
  says so.
- Turning passkeys off keeps the ones people added and stops them working;
  turning them back on restores them. People can still remove theirs while it
  is off.

## Audit log

The **Audit** screen lists security events; see
[Security and privacy](security.md#audit-log) for which. Directly from the
database:

```sh
dc exec db psql -U finance -d finance -c \
  "SELECT id, user_id, event, ip_address, created_at FROM audit_log ORDER BY id DESC LIMIT 20;"
```

## Upkeep

Swiss figures compiled into the build — the Serafe levy, the pillar 3a cap, the GA
price, the HABE survey waves — change over time. The **Upkeep** screen lists each
one with the date it stops being true, and the administrator is emailed when one
falls due. Updating a figure is a code change and a new release.

## Backups

Back up two things:

1. **The database.** The vaults in it are encrypted, but it also holds accounts,
   households and the audit log.

   ```sh
   dc exec -T db pg_dump -U finance finance > nafin-$(date +%F).sql
   ```

2. **`.env`**, above all `ENCRYPTION_KEY`. Without it, every enrolled two-factor
   secret is unusable.

To restore, stop the API — it runs the migrations, which would recreate the
tables — then replace the database and load the dump:

```sh
dc stop api frontend
dc exec -T db psql -U finance -d postgres -c "DROP DATABASE finance;" -c "CREATE DATABASE finance OWNER finance;"
dc exec -T db psql -U finance -d finance < nafin-YYYY-MM-DD.sql
dc up -d
```

This replaces everything in the instance with the dump. Restore with the same
`ENCRYPTION_KEY` the dump was taken under.

## Updating

```sh
git fetch --tags && git checkout <new release>
APP_VERSION="$(git describe --tags)" dc up -d --build
```

Rebuild both images: database migrations are compiled into the API image and run
at start-up, so a restart alone runs none of them. Read the release's upgrade notes
in [CHANGELOG.md](../CHANGELOG.md) before upgrading.
