# Deployment profiles

Direktori ini berisi artefak deployment contoh yang dapat disesuaikan dengan
lingkungan produksi. Artefak di sini tidak mengubah perilaku binary dan tidak
menggantikan review keamanan/operasional.

## AppArmor

Profil contoh berada di `apparmor/icoriadb`. Profil mengasumsikan:

- binary di `/usr/local/bin/icoriadb`,
- konfigurasi dan master key di `/etc/icoriadb`,
- data di `/var/lib/icoriadb`,
- log di `/var/log/icoriadb`,
- file runtime di `/run/icoriadb`.

Pemasangan:

```sh
sudo install -m 0644 deploy/apparmor/icoriadb \
  /etc/apparmor.d/usr.local.bin.icoriadb
sudo apparmor_parser -r /etc/apparmor.d/usr.local.bin.icoriadb
```

Uji dalam mode complain sebelum enforce:

```sh
sudo aa-complain /etc/apparmor.d/usr.local.bin.icoriadb
# jalankan smoke test aplikasi
sudo aa-enforce /etc/apparmor.d/usr.local.bin.icoriadb
```

## SELinux

Template kebijakan modular berada di `selinux/icoriadb.te`. Build membutuhkan
`selinux-policy-devel`:

```sh
cd deploy/selinux
make -f /usr/share/selinux/devel/Makefile icoriadb.pp
sudo semodule -i icoriadb.pp
sudo restorecon -Rv /usr/local/bin/icoriadb /etc/icoriadb /var/lib/icoriadb
```

Template ini belum diverifikasi pada semua distribusi. Audit log
(`ausearch -m AVC -ts recent`) dipakai untuk menyesuaikan izin yang hilang.

## Admin API OpenAPI

Kontrak draft Admin API berada di [`../api/openapi.yaml`](../api/openapi.yaml).
Spesifikasi ini menggambarkan endpoint operasional yang direncanakan; status
implementasi endpoint ditandai dengan `x-maturity: draft`. Endpoint health,
metrics, backup, transaksi, lock, dan rotasi keyring belum tentu tersedia pada
binary saat ini.
