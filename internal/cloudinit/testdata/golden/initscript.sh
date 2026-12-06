#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.8.0 hash=16dba9e7ba98
#
# vCD runs this twice with the phase in $1: preCustomization (before vCD sets
# hostname/network/credentials) and postCustomization (just before vCD's
# reboot). Contract, see customization-phases.md R1-R4: never reboot, never
# exit non-zero (a failing phase is terminal for the VM: "Customization.pm
# line 637" / GC_FAILED), every stage idempotent and recorded in
# /etc/vcd-stage/state, and only work that makes the next boot possible.
set -uo pipefail   # deliberately no -e: a failing stage must not abort the phase

PHASE="${1:-postCustomization}"
LOG=/var/log/vcd-cloudinit.log
# On the root filesystem, not /var/lib: the disk stage moves /var between the
# pre and post phases, and state kept there would be copied away mid-run.
STAGE_DIR=/etc/vcd-stage
mkdir -p "$STAGE_DIR"
exec >>"$LOG" 2>&1

log() { echo "[$(date -Is)] $*"; }
log "initscript phase=$PHASE render=0.8.0 hash=16dba9e7ba98"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="f8043f03"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.8.0 hash=16dba9e7ba98" >>"$STAGE_DIR/state"
}

# run_stage NAME FUNCTION
# Skips a stage whose marker exists, runs it otherwise, records the result and
# always returns 0 so the phase keeps going (R2).
run_stage() {
  local name="$1" fn="$2" rc=0
  if [[ -f "$STAGE_DIR/$name.done" ]]; then
    log "stage $name: already done"
    record "$name" skipped
    return 0
  fi
  log "stage $name: start"
  "$fn" || rc=$?
  if [[ "$rc" -eq 0 ]]; then
    touch "$STAGE_DIR/$name.done"
    log "stage $name: ok"
  else
    log "stage $name: FAILED rc=$rc; the phase continues, the next boot retries"
  fi
  record "$name" "$rc"
  return 0
}

stage_net() {
  cat > /etc/netplan/01-netplan.yaml <<EOF
network:
  version: 2
  renderer: networkd
  ethernets:
    $NIC:
      dhcp4: false
      dhcp6: false
      addresses:
        - $NODE_IP/$CIDR_PREFIX
      routes:
        - to: default
          via: $GATEWAY
      nameservers:
        addresses: $DNS_JSON
EOF
  chmod 0600 /etc/netplan/01-netplan.yaml
  rm -f /etc/netplan/50-cloud-init.yaml || true
  netplan apply || log "netplan apply returned non-zero"

  # vCD applies its own network settings right after this phase and stalls when
  # the guest has no working network (observed: GC_PENDING for 20+ minutes).
  # Wait for the address and the default route, but never reboot here: a reboot
  # in this phase is what produced "Customization.pm line 637".
  local i
  for i in $(seq 1 20); do
    if ip -4 addr show dev "$NIC" 2>/dev/null | grep -q "inet $NODE_IP/" \
       && ip route 2>/dev/null | grep -q '^default'; then
      log "network up: $NODE_IP/$CIDR_PREFIX via $GATEWAY"
      return 0
    fi
    sleep 1
  done
  log "network did not come up within 20 s on $NIC"
  return 1
}

stage_seed() {
  mkdir -p /var/lib/cloud/seed/nocloud
  cat > /var/lib/cloud/seed/nocloud/meta-data <<EOF
instance-id: $NODE_NAME-$SPEC_HASH
local-hostname: $NODE_NAME
EOF
  base64 -d <<'CLOUDINIT' | gzip -d > /var/lib/cloud/seed/nocloud/user-data
H4sIAAAAAAAA/8S9/3bbOJIo/L+foprW17YzJiU57nQit7LjJJ5sttNJviTdffckaR+IhCSsKIJNkHLUifd17nvcJ7unCj8IUpTsZDJ3d2cmlgQUCoVCVaGqUNiPU1klYSyzqZjt7UPBs4QX40F0PxrAnKn5eHgvmbAH/McJe3B/Ly+44sWKX86lKjO25COYslTxvfpzLmUaXhWLcDDcm/6ZZM1v9irFCzXaAwhBt68mVVZWewAAs0JWuRrBO1Ul8gN9peY8TUfQn4isP2FqTl/uw9s5h7e8KNhUFkvIWTmHnCnFFayWlzjEZSJUnrI1jnEG5ZyDYksOK5ZWHOa84LDgPFcGHP7O4lhWWXmg4OnF45dvQCQ8K0XMUriai3jOV7zQA00qkZYE8koWC15EBGTGY6lGEMRppUpeAEuWIgsM/Fciy3hyDBMes0pxQAxZkhwoYGkqY1YKmUHCc54lCmQGccH1d7JIeDHCwQyk1qSpIVfAMlnOcVQ9CZiKQpXHoGQ9dbFkMw55IZMq5okBV4kEhoPBXWxWcGAZfTwhCul5VSIZ0Xemh+YXkYkSYpZlsgTFS2AwE4mmMy0iCKUnwRMQGUykLONlAleinHuTSXicsoInIDN+TIOXc6FgyRZcgShby5IXYsmKteYSjZz56pK+arBSA9FUxgvlQ4OrOc+AEc9cJcTniDHOpMpSrrCxUCAsfxCPnwEjSDxxYAwFWFXONbOUHKayAOTfY803NKzMecFKWRhwGed6nRnMKq5woqyEKRMpwgZVshnXE8TxLjWWdqfttbl/whRPRcaJl66UnpQsEkjlTGSarixzONg5yKoEOQW2t2/4uAsLg6ooI/iZr0OZpWu4klWawIQDg0RMp7zgWQm5TEW8RhDZ3r6ec8bpX7MhDhTIq0xzoQJWcLOPkCWiPaXml/kV0nEEZVHRLN8g17LcwWa4Kl0TH0HBy2KNOKfyCpaiKGRxDFdMlLQayHD7kOSLGc0dRKZKzhKcPc5WZDNNpIz2eJUnrOQgC6jyWcESjgslSkI/2mN5icIL5eUIPtMancd/VqLg8Ik+AbzmZSG4guDeQO//a/rfJ68WM9fmOeJhPwC8FUuO6+G62E7Xe3s5ixdsxi81XpYL6m8JR485ntCmYqVYIebpegTllaQdCKrkuToGnOa6nItsBjxVHDmfwVSkNGkGVYbL/YYj0eJKlXIp/iJpFOZzpriKlgn8n/99Gp1ASJyDi07CgDiY1iBdIyjNO0yvzt4+THgqs5lCgcBArVXJlwmNdgwoR7TMMaICiawZ3ey1A2Uky7JSJfCPQpUw4VNZaC5DiapgKZMq5VBUmdJLWgsBgieRXRVkEsUVTAVPk5GRUyBKJ55qwSSSCM7TgrME2cuJtkxqeCwDjswGISEhEqQlygK4mrMS6ay/R6aHOUvgkEEs01QoFO7uJ4IlSsXTqdldc7biUPBcFiVPjlAWhIbbCAeWJBDOUCzfNUIPTh72E77qZ1WawufPehMBbJUV8ipT0Odl3M94macs6w+GofkzWrNlCtNCLn0hyjJUGvuQ8JSXXNXYHyj4YRDWLXV3UihnsHr8xOz8Bw8QfjydhavlFSs4NSOIQkHKp6Xd4A2eA57NULZdFbLkQIyJYoG4FReYtHrBl3LFNDAcNiLGQVxUXIgclUfGSyPRjMxOJK54vbVH+BEZx+MqAmgQKDiaEooWFptORZYo0rAS2TmWWVnINOVFuESZ4USqI9JeSynRFFRVrMSKo+z5WEKp1bVW5bhrcYblvOCcBI6YKYhTJpakvveBZ2r44MRnjuUiEQWEeWNliW14PJcQZLxExEbwacUL5MERnBwbmw/tDPN7cgwccch4qUbwyQw0gk/JPM5Pjaw5Bvx0z31iSVJwNMFG8A7RGkQn0XDQPzn9cAyFrEr64VMpR5DwKavS8hhWgo3Atb3+cEwmIRmYBQ7sgwxsux/uBh+ur6+vA3i4k4Fp2vF8KRO4Nxjc3LRYQjhtNttkawJqfgaW5+l6Y7PRcoOai9xsMMXjqhDlus/imCsV4VICzxKUvyKDIBydP3+O/w1IABGgnC0vdXPgGZugXYCajDQ6CTal5glxH8ucNYK9UYvgV2gKAO50Amd4PpU0IivxdwiRqZRMOYgsTquEJ9E2aSEyxYtSuT1Bu45+MfoVnNmrcWlKLJ5D+Ccc/PG3kRZWONnewQ7qNIWZ0YiKJxAKOOj/4SjWF+DD3AHSw0dM4R2EH6FfqaKP1nfaV3i8yAues4KHCStZmAi1UJGawweyajODw+36fP5s9lv3z6gm8TSAMkNklchm2k6YCg9LrR/jMoWE8aXMwoKnkiUeu/ltNJNAGGbyiv43nJCps7ivwkwmPMwLXvA/VYSbS8Tcgdm7KkTJL1EYqdEuhUHtiAOg4EqmKECgvBIxJ7GBe8kZW8giIit5MWUxJ3ZltlMCSSHzUGQRvLDbKJXIYgp4JqvZHKqsFCkwUDyWRucoWRUxR+355N8fv4KUM4XGjTv2vHj2+JjMeTKKtEGid6CR7nbUIwJXsoVRYEYUaQF1Bk/kkolMjf87glxkuskslROWuknjcUdzNx7ARobjaCGSvp0ksVyU9JH0KmYptzwIkPNiKRTKXjWCg8G909MDWktkBp6V1qgEePdaA/tgPj958WZcy0D7pUN4j2b2iuFeqg2ZzYUcAWudEDS5UC8ocy4iUEaDzVErSzT3C67iiicwWcOcZUkEA5Sr9kiLAgkKPq3wEG5MpRDoyEMHjDQJkYXYpJY3ZHNGxHBLVsZkkHr2vlCAPUqe4ZCWr/KChwX/sxKK+FEr+GNg09Ko21eFtIyAC8hK1O4wHOS8EDIRMZ09ZjLjm6tYJZIXKkr63kGytV6np4Mt67UPvzewBVx8zy44NgcTnGX30pA4d9B2HMrQ1p6g2FY5j0uuz9Uk+eulzQu5zMvIgHui+VwZYQnfEQkLXpZr08L8cP78+fjw/PnzI3jx8tX5mze/PxnB+fPnexu0UnP8b3KJjC1mUYL2I0obVpXzmts3qPSqmiz4+rw+MKONt+bK/mzQ39rg50nyDCULi/GAsx0Orlr5WsryOanMTHZuvgEt5j6djlRZsDyK2aMqS1L+mk9HdIRFHsV+EPOiFFNEmR+jYMjwZ+qtT2ZhzEKvjcJTCGrbosri5XbVmkgjilCnErhyXpAcrE2PAwUxu0TgKioLVLRJg3k9pTRnBe+3MKnFUDgYRHFRfpkgCvH/Hl08ffYCHl+8fvvsH88en7+9wC9D0+KXZ88eqb8ePz7/bTk7v3r26Hz27Ne3F2/eYnMfyMWLJ5sgbqF08CC11vtJThvmhshKqTcvOiDJHid4zBrguFWMVCZLP+e8cCb+kxdvYJHJK1qApV6iesPqn8yScPJimqOMhq3gEFUbHg5Vy9PxAgl+ZFwvuXbrFQxVlQFHWOUpi600qEUheYTMQCQV9HkTZIUKVxp41ie4D9bzag6/CgpOZMNDipWK6NsqeY7kwa8JYrFkqUCbyvEo4TbhaDkaF0kEnnnQPh0tkbuJSS+RSS/N+BtiFRHU+9uhbg2YDV6zCu4ElgwXGF3GzV+Gg4Y/ufXj0PvxZENoGQxDNKSipL+4r3ZIKrniRcqseJwUlxkvpyItedESGQs8KKW/aNgjQOA88eiEZlpcpki6VF7VTmBGcGKZZWXB4gXkrGBLjguGyyVSnpXpmgyXHEU8ShxROh+H4YrSemp3TdTt/x3TzaaXDpVNaU8zuJFkGS+jSSGSGTf/hNk0jFmahiInza8AxjC8Ret7pnmztchXp5HIL6eyuGJFYr1n7v90a39tDOmPIWWqRH5N+Ufy6ZNjHU3IvCpyqfjIrBJurxS9d3Z7JaLgcSmLNfamfUZdaSs9eBD+9ddfYZO8xDiFSLjaOP0/eBBWmfhYcrYMDUlxQXyH5ISjRDAgEm1MiE6DUy9IJwrbVyeWBY+KJV9eLtlHGMO9H4eD+/fvnXpNHJtHPkuY9if3Toanp4MNBllUE9wFqGz+S4osjOVyiTaimnfpmh8HW42o75qRHkBzG0JeSchFztEOMt/jiCxZAg7n9v/J6N7p6V0Iw1IueAYfIcRTV4zkXOvvrJYOyeev5uzkh3uj9d4WbYq4rOIkXPFCTNdhytayKr9mUqihERjPVuBNbh9eFTykKczQB3m4xd96DK9/PLK23L7r/JrMbVQKBMIENfCwCXh+hUQkJCR4lkCVowixEinnMTCFYYCpLCI4dyBJ+8DVXCoO/RUrYClX3Nqfc5ZOwyu21j5Y/JICRcdkf9IZjyW4b2HJlWIzfuzAehyOqCKPo25E7YJ/I8mYyHiR9HFdU17qWRiHWIHOa5rRoQ0eIe1Iyt9Fl5hS1plfFbyDUI9ZivhP1vWBGNFwp2Gm4OIjj9+UrChfof/w4qMoYQBj0EuOp9NYFigJLHDiS58tzffPXz4dI+H6qZwR7ximSeXMtOAfeQwPHwa95y+fBnDy8Hsr4lI5OzxCdxv5Dt71DtGshPCZOvoAvTvBGVzbQXCm44H9FM95vKCe+7BE70suRYY+cn06uEw4TVKJv/jlbGI64XAoCJdZOQ56wwCuGP11ov+6nE3GQe9uAKqIyRvt9xRT+A5/GPcO0Q26zEoIMwglvHn56+vHF7j/WDHjJQS9ZVYGvm/6CD0P795B+BcEPVXEAXxoelgMISD4x/mz54D9jcMdmJ4c0OxsmMRRwxIR/7/gZVXUAKfCx/zdOwh6h8iqqcgW6PPTiBwF8N148yckRnB0SzRlBgjr2NEedP+vQ9aQfdw7TKYQPnoKYSirMq/KMS5lB3HhM5S4KcMh/lVAmMRwMAgfHBw5mGLqqG/Ab5/a7+evX0BM8QikP9IFVwpodDmlWdfrwFMxhcNDizX8DYbwk+UlODq6Bfl6n0zn66ceCdkEj7a9TwbU9dOvXHviKrnQo5mVgkNvzCML+Nr8SxsLAtzOAQREZhRLw8vVzPyRrgIYDjab91Mx8buc2C4n1OWu27uaZjgL5L7BJp0IayOFND7YmCdn2tmC0tPI/5osHKXXcK9FAR+SXNjW1HZwkwLkmaoK/q9QgI+kLMNSLDkeiJgodurA/uv7HdJ9qko22XQXNYOXQICOQUQ88rxFE1Qt5CVC9lZNmC6B4g6GZ+6QXWkifCa8zUqtC7Vkwu+d9lUR/I4KmUKPJt8Bz/q4lUKQE9Q9lPpgzn+FKiHFoG1RZSOwvIIenzVPtOjTzYn1ThzQqzl6KCzTQYwmapUDX+bl+hhdpSvrV6u9RAgBvU6bMVID07TE84bi6HfXh0gM1mpUzImXnD8VpnAYJaOjmMfm+OMAsswEnInUXqaLKDfX81nCl7nULIROXphzlpbztaa/dgborYDeLnQ3ZmTn0ACYP4II8uR/VlN7e66xeXBBi5J8/gZYEdeqXDe9UZffrMNVEbtGX6epbYhgQ3dkVnN///1WTTr+Ck3aEs3BhlAHK2g9odbQaDvtia2mxJkmNDJPS1tzTKnYAmaLqm8Do9MgiDLoQt2Faw31P3+GT1ot6l/wWyPugzMo4vHwzJJiWPMYkYBGtUQ2q9lNBytJqCmwckONb84ZlfTFEzxnUOdtXYFQ3JyoRVQz9036tKPxbm1q945WpUW8S5E2t+JUZELNjf9cZ3Koejo7tGgTTCIz/mXqdFbIqxBPNd9UlT4t5FV9XkKPog4Qai8p/kBnqNXjJxTA4QlUalP6nqNCyDjErKA0JuxX8mWespIfYHZZUQpSqCUe9UhCk27QcW83ismdQ4gnA3gqHsGkKkEl7C5uwvvRyQP8kjRs32S6KPgxuoffkkD/7+GQ/kYFCFVWKRzOodv21SJFtU5aiaKsWEo6+MwEEwlBHSrSqUPcUxiWRXTamj4AzwquSemmSz5/ePWb/vf5b2AC3zWZb6HIECdtNWDOlckrQtQzo9YwQwvpwyCTocwjeIbyMLVeyH1qBqWs4rlZmpVMq6XNuuxafLQpKOcqrO2T357Wq4ODl3MuCvI4I4ZaoWKYzMSv6eTcGcv+Yh1bc/43PRDjpC936Ln+Ls3maRALp0ON0MY3iRQ2okAEJY0MEz4XWQL9W8mPwhiS9Xh2IvlqHFgQq1n9d+p9n65QsuBn80WMppyPvONpADq1LNHzXvTvfKZPd8I7/Tu1WjfneeOyg3AF6UqBRy5ckRYx3EwyCc9/+wVKKVPVFAVnboeVEtnzyqLvUadW6B6FzNR7h4gG5jLMOUsEJg6GElazS3LC+rNtLK0+98IBeIdeIl83vHT1lfBoCdomjoPht/XYazULkPno73TVwWTbOYTEJ1FbB8spQ7qDpMNtJM1X495h3kGC3JAgDBVPeVxCYIg87q1mW6kBn9EsTyDMhv5kdcLhb0/7z3+DnIni2EYpbBTOnhRG4EiHBo0WZppP6RzagEkKjNBIluGAxFO64h9LdGy6QxVm++Q2l1oWy6h7DfKddM8k5PO1ohiBEa0Thtnjvz0FJMcXEPzszH0g1O90MJDHMt09m526OePQhKpQJZkMvqOdu29j77kBuWKxlSq4Zy+d/kNB3Dp2JHyljx2oNMgwADSHvJMH/jDuHaZqki4gRNouzG5L+KrNWpvshCDHvcOYlRD01Vr1ydXbp9Smfu8QT7AeuKO+QzbYJe4b3IAY1nsSAXRyB/EGjlKfINxgZ6AWIs9tJNd9TyHXLzjFeAIYSY9wbpTCsirHvUPXXJvIZlJ2OtixnjsZ6b1/8z7T3ByIGgJQfwgfUo8iht4nWZWj8LqeE0+beGMHntwSa9M4DDE5DbdyKLK8KsOyXDcnUnAl/kLjo3RzGg4G/9/tJmZG8WB84Qw3j0MZFxh2BUezTBZ26mgIZ6qkeMOZvSEzs4a5440Othh2sQV2yAs54U2KtAhsOdx1qxK+wuCY4mWZ8hubtxjTWVVmn2TbpGZTQphWbeBaI9St6NgA8ZxlM446wFmyOo5Obv4lXinRTjpLZA+eRtdk+OcrvbR9pxBQr2CWA8ptl0xTDxDBU/Sy0fUi5oPVwx7TGlOWN/bRho1iaz0aXWUAmaH+arntTMKJmssrc70K/7PvEATFuZURGb/SXnTtvHOo28xQ9NRRuooqE17gQQPPCB5QdsU85545KVWZyQ6PvpYRzMa0GOsFbW4zpE7g5tTLV7h9zL6RC2/nTAvOx73D1WzT4ljNLvHXy9g4LXaYGUcboZtP2HUUDq4DCGcYpNsmrjVNkT691azfS1d4iulhb6CfShVsyCS3EuEawhT+hnLmH68vLsh2Qxg3i1OLJ1qSYca7ETQothYeDhFYER+NoCerkpw9xdrlB9v/VynnOdgU0K9a6C+fMYLoxJnNmMg0wj6aLcHZmvBm+6nYKXN7qxle08OrO/4KntnTuD1MT0WaNi1jB7gBdkN06UNVW3xNhZWFU1Wuc2ToSboQCYQK3v7nqws8Qug7pTWEHaaHOahpWI1jGv9YnnzmH8u7+D+nPn/pZdL77WSqPFSb61K3MA3MAm2S2jMvP06VP9bHqcK7lFdTBf0uHqKlaDQy3slu6EFwtLdpX3u+CSQDTGWVUWDD4N0wXfWsbm0ce7ANla3BhhhnwKpSLhkmjKbpOrjJAiaQ6N0bgY7BzqHvYqzZ0MULjT3tMhkxlRNe5sRZ59bvhIyKrrf6WpJOqBMZ5FKVj/1glc7Ex4O1zFpRpWOIZb7WuRmokVzgxzn5ULnoo4s61nEsmKADaR9+/fXZkwivZEHBKX/N83hpbdsImZ2BSxjRXjE6atGtqRg3yL6+I6YTXNvZbUtJcSdEjzxYJumeT6c8Lu20MKxGUZ1oh8O00/H07bymbp0cfOP2Ihq0s7bPMyXQfjFIXS7uq0vMJ1FQyJSPHFToXj1UluhMlQXeZDaRtPChzrLZXNPwoQfQ5nXaJaXlJIBugYQyK6tddrjStK6YLdfh6kXDzLCivvtq2KK+C5dUbuYIDBk17AirmsuBCHaf+CuXV7wI43WcGuNOMxAaTgRM9zKGXATnsGRkPRmC4RnXwfP2NN3ZR+SE86xqu+z5b7/0vXbu/jy6fRfCJVA6mKJ07lfyB6toa7qZ+eGX89c/X7weU7YbuvA9bkQJYVqRvxOxb7fZ6e1sujvNJ9jm9txipaP/SSPZYalrSVazoZ28YeOkIXMTGex1ugo8bYjebylT9CvnK3ODdjUzf6T2G3Q3oQGInrflYqpAK89CrbMY6BiPR+o6znkGidzb5pUMemiMbxx+NmwrmivJhWwG5p5DQtiOQIPwGrdcOM5YoDU1f+NFcsw5NcHXXZ4Qk2OlY7ACJmu8o2IjhK6T/WLcOzw0PeAODAcnp81/jmr9hlerBFK7d6j4nzCEe4OjBrUcH0ysd6XT7CSMyIoxxA/DGS8RiXun1o/S6LAP53SXUB8xSpnyguEuRoTq+Et/xuWSzkYFanORzeyGcrgdHhpyPBzXMdMQhoMf7/54Orx/cgrff29a/OS1+JvfYiOo13l+bS2lxxUmSQGnSdZklblxKKmpp8c/bOce2c9O4285ubdG1Ya6TdUwTGU/EEKY+JLg2YOqFeD+Q7oifsHellHcvrcqCHf0Lp7EMAKyI4YQMKMP9c846J0GMFXjoPeDz7X36mEpAwjSFdKKZKTIZpdTZUff2BaW7YKeAefCE7T8uzzPpmfzCGiujV6ZX3e75Kw8Yxnp3ZYLN9h2tNiHF6T30IGqlasfo7NAbSSU+aarcfmQT6MBkfwbqNImKcsWte63xxclZhkrK1tfxRHInCtyS42bxJxPAYvpnDWxrD2i9bDNxDE38y/jbBqahDzybNtjLrMWC0OtJMLpFMI1BM0GtWYxch+1Bp65bynuHSoGAx0ObTnsnX7SgG9CAZVWfQj+MjTwYqVHEAvFb+8IkoI7c4eZCQwFDdR91GhDtgNPhFvv02p23e99SlfXngz3tm59eM27z6+bu3CL5xzR9ACbVKDGN5RLO1Wdaoho1UtXPuuaFHDl7zF/DD/RZqqaTIyXxljjiLvBv1PRnsNf7TlsQ1RDx2ZgcVaIgz8eGTdhaaZsadm5gF7SD0riuhHxfW0L4ZV506QbrzrRyGBVQgsimHwdt7btIaeirVTQMrtEmdWhUTC+ruM9qiSV4n5XczEtPUWndQf/SGUF1PjwCPhei/7foYPvhpQtc+0bG9VhPlozL+aCx+GOpR9sThIPJ28WItfnUbotgWcRkwFntmpb6NvzW6RP9hojuqXjQW3kk1mPg77ObjI/ttQHoSOfLNyJz4OJNxcn3CV+GnSF8qrb+HGngusiKk0PgE4D9aAeZtIN1seSSMfAtHMiM/4inQwV/KorCpQSmKlvhJCxB576MSuptmf3kUEWwVHUWmMSZ4epgvAcBb7ayFbXOn4FB3+kUpV/I09Q72BHjiAC2RQZuD4tjsD7IF+ZRegQbicDHN2OU4XSVP9CHq3/lgXg5W4Ien8PWja+3VJ/Gx8GYWg+jXs8ONphZOIOIemF+wi99UjEQwtqBL1Pd0ZhJjN+7dm3+owWsn8//1947yDjIQrm0EjmoPfJ9n/39w/XgaFW3yxzv97t+/AzGsGmdQLxXKQmnVnf5MDCblxhwKfC0oM2ToZfmOxrzDwrPIAZpwQuDeOQR7PIsTRuNuSGkyNjC9XX91z2Ipo80a2o7YnqRJU9HnQR2YlOc1UWvTMdwnMqMpZqg9wY4CfGNL9rTPPaIG91JeENVSWSrzcDsHet/5XxHbWV/1HXfsCu2zk/kxqW78Vt6L5uZez+3ofXWL2JY150yoFnuniarStTO8vQzUNEbDDPMeXFoF/Ig4iRdIwOaJldFrrIG9bjK7nKsSaJyAyflSUvMuTAFXYgPkL5tvSgudoUlslq5jElaYL3+3+8+2P/Q3Tn3bsRDTD68KH3CXG/9r7ZTwJ9e5M8eLcEQlO+BRTtLMKlGNOKQY96oqFiq5woGMBJAA8fdnQnQUF40RKsR9AJKmil9PpnUMN/KsGbLzav1/1JVi0l7Q4Dis2dejdnnNXhJQeblkjwYHOHbTbsHpEG2oVsbNqf1F31HR0N+cQhe3cLsi45GXtuxbTZatuQGlsDg7I8a6ee+RZH3+t26pn5JWc7XfwdPlwjZ9FssJc72IIbX32w1/AE3iaz+V/kqXf5zd6cXdSDtgdNnCUJTzad3YY6TeRgRtmxmIXgndTxbo+xn/RB0txvNac6B9K0wZgj6lehK65ipAk/GmBC1SkA4cM61h8+dHkhDmB99ol2JQ+3g52UndZKIHYwKZHYFLg0Pl6yFtG+VPMCr2fY2zku3XhrhnGdNuyuEWMGljo2xTNdAvJvT72SmsxmHde5zxPS+Ie2TocDa4vGeuUTcN7KpW0rscSqa6jdGy7ro69LRUbEvlEqsrcpLQvUjOp2Nf5k7vesZpAa77cJL7cUP5kHQ2MenATmns9dYyecBpCvdDRcVuU/5T7xlxjTHDdOWx6pcQJko25c/thhXv+/SD69KVvpK5IkbpEPYyh4q4yYmh7/k8kxX5b34XXUg/T+bVday/9Yboq5OOW6mBbNJIju61ONlYFuOO0sCq+HS+poJHTsSumw86tTNozpvm1WdUO/3e3m1siY2Mj4sKh4SR3uKmATB6+Fdy/tywZvJGwYSvv+vindIfBv6t2QttEhdVqDUkYzQEM48yu69FZnddj7d5upHRsD2NkhYtuMTmOa4rIHLm2GOsipOWIQ8c42SkD6cDss0tqQ3A4bLc1O+O2kltsbdptVJP/psi778AZL2Y3g5Ru0y+uKfhG8oSpJJpE91HeFKdBfUGFtymww1aOdlQe/6PyBjgSBM8wXyDbuTZliXTfG/RtmwwYhvrnlYG8HN4lyw7MMbm33YRDB29YlOFiyNdZvnIjZjEw0lt10qc+BAwBm7+/pa4FyCiyD+xQNpns+dMWcY8IYKxsX+HAMltd5HBh9xhwhZ7ZGtUVPNqOx+aw1auqHO+OerFPvWiGAt8o0YsJTMcEq9zxdo1xTIuHmXglyx8ga0VpFuIA8oYaUKOAQTdpomrKVLCKpngi1eProCIVRLqjyf5V35i7V+TS4FXXyLlbzFgpqUxPtQFty5liXkfItXXO/vs4hEqa4AEuVRK8vjox8vDbI4uDeswm6vDWl7WCeTbTXcrdPN0o1eWihQNjU6HWBWeLLLXNpiCGbLlSLddUpjewQtCdvwmyv7Tfys3G8bnZben1unR3T3HD2iOULSicqWybAPgxYBK90zVETIsA4VqHKUWPB9OFMXw9QoDBjYu5eH3BhZGJHYPYqT12MAeteYh1zUxiamdcUcEdjcXORptajqpPXG/DyapJS8dN4LkxFJ9vOZLFjHAAVbLSlGmMDnK5eaGSpnXIqlFdEn2crUcgMk+oPlEmj80oE17BMDXemZKbHRt7BPZfwyf2TE/uQxkSWczg5iQanxPMnp/gXrpLl9FgmVKR9HPQOI81SUmHdZCoX/P33RgT3Pv128frNs5cvLh+/fHLx4vyXC7zxcRQ0GQbDgxbgDbdBE14IcxnUDmZ7nnm16FheRoYKpiO+oUHl5rwE2kZCkmMx3W8czMsyV6N+X3+O+Ee2zKno29LUrA0zOUkdx6oKtcc46Jib/qljZraPmz24v0Jd6VR53+AlC3ylwP/O1t8O2rOI5TKXGTpaO1Gqf+5Ay++7ZCJDWYk1qJHmqiwERYaXVYplYQvFN8dmJWjHJ8vLvuHYCDm2USDRsvJPP128/Ifp+nadY5gk4dZd+uvrZ2oEPb0I5rs3RLYR9DT9zLePHdYj6NVTML/WQ+zDS3zAhYra2iAjRilHrg42xZDM0zi4U6e8jOdGuogs4R8dJCrKjVvkGJ0rih8bq4jBr6+faWFB+sLKF8OMdBWH9p+D9LOTrHRDXwmqg0j+NSPR3NMNaBvYfYh7fIoBrG3kvuPIvL0FrkwjHIObEiMVU2QOVDlGm/CNg1jrHHZnc3k/3/G0Bo35+U6UCCoxkISTdV1P8cgNs/VQsVxR8AXHDXrTbjCWHbsUUycNOvYlhgkKAQfq738cevGAOwmfeB+P/o41K/VM0FJ2KIzg/fDvB92jtTcLKUTkMtPIFKu1weHeJ83611g+y277Onio9WH9FgLanxhOX5vqYWRyerxl+N3qOWy04Fj20sHDf9DCEbPM4HDWVFyYxGhf7nGxbLSD4MXLy1e/Pvr54j8bOcr4T/2Clzke/JcUmYrgmVbQ5nK/eQhmwdeUCV3bqG3b1tOdVn8x203fgsZa98VSGnB2t2AG+YKvL6si3ZCKGD/3fqc8m+8wfOdW0QygPH4OkR7m+2iWzzZZyZgg6EwLlzD48YcfNgHWjacQV0UK4VS9ed7GJ5RfhEoLD8NoBh2Odiz3GQM50PTemsLnKtU9e/F05FWr0/JxO0CK8kHvkzcdz1XXeA7klpNznaeivZ/2YTCJblWcv8oY1pBPeBKap52UPgRkXka81Ye8rB/gqJ+30ncKXQV6oUxRWRMASY43dsKrQvYv3vwCcykX9XAgsv9Cj6wT/aJ5dDa7m/ZOA9ycJRE8wQNFc7fQDjluHE7qA4aRWeYJiy4y7PYbPrl49Oz8xeU/Xr988fbixZNxJjNRF4p3MiKvihmHMESPUkjvBnH0gL43UKBzAYxpxZIVy/CQFWIWufs6L2QYpwIPobtRbLEU2oPmnYiTAeLH1TLEJahr+Bqpj0K//8crXdH/Tl//MSbC941ENzXolyxjM170jR1aT6HhQW5gVeL9HQpmYHzYepCsOdkCtAE5ZCsmUtQ2O4aon0ZwrwyiPJysvdpz7UJC3oMNjXAW0obkq5xuWRdXtU+vNZtgdoF9taquN9c0CL3F8Eb+6aeD81dvH7988Y8D0+v81dvR6JX5fTT6VZPdnP3C50KVCoJBcNbd/Im8yrA+ePirXhekm+28q995Vco45Sx7hiy9YumOtr/WDGxGaTXG6ZhPJDxrjrcv3ukCQK8KaSSC3ifJMTjCoGS2VobzPv18/83lL89evHw9DlbD6K7LY8HvzZFrHOAP0YNwGA1bug4PXA5CxwGAcK1PU4v76heRyeI1z6WXcmWMWVeYsEsDOIHmuZLbxy7z1z4MI7Alic1dEgXqiuXmURRLBCfQrlguMcWZtfZA03xr53kgRO9jdOfo7/u1uUZ5BDVKJ/gYI15lN7Xg9XLZKvOHeu7oZUONV3BXFpN2gouTLmWiKws0C927r1sV7xu/+ZXBnfen+9ftvh+NMEb+SAmYb/ft92qB7/cwryy+rkrdrH+Pu4knIy/LIUWWdcAcIyTOJ6lTnqxHWC5MngMc+nhTvXNhy8AbWFh9RMRU+lMX0zK4sKKgNAKn2bVdmssEqwlkM1dv1PNe2iugLDvCN+3WKLS8Ktn2aj+6srOVoEuHduXwfEUGctZR0313CffGiYoixXYVyNTk61sGjJ3BZbr3Pi34+touCtOFTOuVo0uI7QU/Q9NSlO5ZSEw1NRQ9BjyT+SQ2j8h2vLgQbNpd/uWtfTiZbPNoQUXSWMGvpEjwOd48JxMd38nFDUTmFSpI/2YnoKrSOChTVF2UkPAMDSSTCnyMzyzJpPazaQcqcUgmG8AqxadVamumR/C0YkXivxbMYMYzXojYO0/h61ZtQA5588CbZnhWV700r1VaPmrWbrG98Va84sWGLfP9983zqm4dJX0kz6a4drmT7eZGYrqGaQah2gJ1S18a0gFoIx6+7ga23T4xTI1QNznAjJkEHcrhbmSTkHlhnvgxDysizfHyjX2wJrGvsspsVKee29c/6zWs7xrVb+vS68ixzFYc7RmT72THaRwkGqDsKzUYOfAki3tZBL1C1ltvXqnAKANeSbMcEpdFconFPuuTKX2FJbOxLHm+mIV/VhiRCH+HcDo+6H36TeN1feBRpov0NhJM8Kx7YTzY67776cHqsLE/ucOyQxgNCMOy5lvE2VxLabQ6g+sW67b8CWGdPy+m3SO1ANz6NOIO4msI6imOe58c9OsAnAAHhU+FG5uZlF1YlSK1OsWijsEumMs08ajmNWkSfLjtXP3lM6hH+wKUncx2f9hUlgaeuqLwsIPW3qOb+EwWqXtfpXRxN172l1eZNo71fvLgmeMthkXp2Xa31dzBGHcOxkWjj/Z9CAbD6CNMRMaKmlvcu5skUe2eghahEF/7DKF50bRu0DfPq5VymbaEFSelQC+sm1LcLaDWM2CWqJ6IJ8m6ZHUNybTDmrBNDYTaB1V9x6hG9+BDHe49RptN1q45SnmkR84wowfBQ5HV+cqo/d6QdZg8pvzDsXlsliJCDpx5ZAmbQUztIEGLrKhNd4yKmtVwQbUInhoSehywT/Eu7R1qUk+vrnlCy9Zg9ESxeRUOre0aGHnaDQyS/gdK59yb1FXm3sPcEq7t5oXNffBNmKpmqV1jE222jndr7sI/p5FlMpL47qnY7qb993cIgwPo+t2g16KLmHoP0Aq8TFCqL+nvuWA+2/4whujO5/rDu6ALHoUxEN3gw+edI24TwXbgoYAvGOt2Q01Fc+XtK8PdwO34G2u77/PdSfQRE1XY0oikx6+fQZ5WM5Hp85kRv/iwqynO4aAIGdWAorgQ0WoY2fYoH0juKDhULEsm8iM+Wj0TqizWR3jE3Q1H9z02jlEU1CjAlQ4o06WjLf1nRR4jgLgQ+PasFgwIQ1tzaDyZvQ9jsHFqB6sGRJpCB+gxdp+XytWlw+TtlM9YvIYloyKSR3h33BzvfLF0VchsZvUNCpVZRqEEk5t+xQr3rFJDZNZPyWElbat59+2z3cZXVsPFiHot/tycTQhDqWrJ698dNCMcDTmsrjMreKm5YLyVuqa5XqjbtjascGnYaRy80x1V9D7Y2vd98CFo9V/w9dj+7RvkteS4gIM/PO/MHTNL/6ux/+Huzj1Yv2jtvY29g3G/RFrtJLiBatq4Pruo3kDE9bg95Rv93weRtqgu9ZAfgg2I3lq0RU19oW4fzjMjker3pG2I0jxRreeoUIbEpuRkfQbyIC15McNtQ8rYXODwZRWVECPDb4KZBrm+nYBu7Ah+t4k51rBp7Xq8o8AcJHP01xBRpKEDak1OAjNj4ywwj8BbgPXBIHpt7NcXbFkjpXgZ1LalyTKs16P3qckT1+8Df4HMj5pQ3oIQnIOaoQjrMbSWFztFq5PgoNnva8ePJNXiUh14NEXamE7v7VF7n1qM6QX0dAuAug05rMbwPrCapJFNk7NK8dHd6MF7d/KtjyaNHaPPlDvYvvOA2EGnBlQkk0NMR9uRmomMF7yIhPTkmAN3gE9sJJQCRoYCJgt15goFH2rSuf11vcVQpIhIncngmxFkM14VUgfdfda3mxLPIBscEGwE/7T14QHYaIFJPuhO2WjSdGLVP9/gxzQOhg0btlrmTW9FLaI7WfAG92izj/HDYUd7A1X7ntFbuoFMsBWqQJ+SUH4XodDIOMa8U7K7Fnytnf+djHnnjK5J1R5VvwkN/ppPg00e8X1fp5EfVyH9L7iqHVWJPX27HAqjNuEwk61XLeqcBFvpQF8QOzquLRGTN4IBHJNFd2Ue4UarBTNQXBAGY/rmKaRPXvDJiQP8/VYuLPvI6A7/VdtTZbt4PTbdVBbBhpfKYmWcVH6bL/FRfYXjpvVwOaV7YOIIDlIWLFOoakMUJ7Xj5otySHAuLC8vdabPeEOkOqLUjXZIzYRP4J3OBQon6/GX5Gh8MBkf9TjX0A+88D/+52F3klSUeID9tKmNg5ufL2MzNvPFTEX44rSQfXyFd9THoF7KR/3eJxf2vO4nfNJ/rWPu0YKv26h9pnUJwwm6HyAM1xyraiVcu6y/MBvn2xL2Kyb6LUg/FbfYE2LaufU2+OvL904T/cD4m8aay4wDNzAyoePbuEwb327jqC9HzHq+rDwyo22jW+003t1xKjZUs1Hept/u2+sdmfYYrAtudfsI8/O+5dUjhNe4C0SuZFRM9HSDTpXVheqVS3pSJSu5eUjfAcRSeHXNiub80NS3v5y/euaHYqamMMWUKZeW8oUXkXAO/8JbSAj+tpePttzJMHwUIih35ebWtzLsPQzd++abGJZryQurLDOTUYNRW1XR3Ykz71aQfdCTVeVcYoJe1Maxa0YOaDfajSZUsYpKlsWySGzITY9ez6h7w2zO1Px18eLJq5fPXrwdB83Hz91y7MPvTJRbmBLd82vzmoHI3B271HqdzGtg+N6nSxhBSJd+CdK7rRKk3dTy7+QYc2dScLZw3fSV4eFgW4r0d7eA2rUGrW1YYD6k9+bfmnvXebem/zRoiNsX7zzxwt/Fk8p63gATqZZ5aUt+pQkUsip5i6PQ2LHL18H3LBcuDtpB9ZPTjsKv2uJQiymE4ZJ91A/q/lBbH268vn5L9a+b8zxQLwgvPoj/aS6ct/HqdfzBfeMtpJ160GO50M8iDDcnbtYNqezwtWcmup3AvKstG6vWwKYD0AYEf5mt2DA1OpF86GaVmKCicCuYoH0iVIz5UmsbTJpQ+EdMhXeb8NA+7ou3N0q5wKAQpS4ZHRKKbCrhP35/o0vtwBXD61FUr/gIRAl5Ieo7IvsQRFGUFzycpmI2N49Aq4AcvU7voC8pgkdUg0m4wlm4fbVTqX6JH/e8MGrJPrvoMbMSJQl+LIhFxgXVswyIDeeyKlyhbJsxQaxvyYdSGg6HPywtBf1bVd/ZL+HBYIBRtvnGrsb+oTlMRWq+TbK6oXBu+ChyAa6QbrDXyR1TcbNdokEa+UBydB9eY+DQ3bvUNy5vuKfqrpni9Up6jJoRKH1jxpSJoBdk07VN/nGF0SmsT7XLdG/jl8S1LeemWDuyxr4+3Lv7r2SRMO85a2u32ModscTUVAZTfgVLLFijrxWpRuV9XA4TSDX/9ruvfHbZYPdOT7fYYO9+zUT5wXx4wvUs0HHcvP+LLIkX3xt3RzsK/MzYikNlN8g55paNyV4Mpyqy1Rw3Hy33MAd4RGs4dnaU1SemFTQNrGbfN5jK9VwsRWnTcd9w7w3nd290azthvD42lhlXcxcBv/jIY4Iybhu7na/D3qrDZtElwNJqTGREoYuPohyvnRP/rd6KBBOxHw6WInMzMFdg7Ax+Z/ie9qP1mO7XhZXihaHz3i24Z/sy/PMM9EvHu+smJc8VKFJsvZNXvgFHPJZZQpWgX7FyfkHm3k0vBfyrmahF9Zs54rX2sI5lFqJYrQre/AHRG/7w7VlkG8G/EYe80rde/NteL9/AoUlN0f5K4/o8Nhmq1rWHc1Jjc00ylBmmjN5WvhCFv7JvFzd9t8sA/mYstY+eBLIs9HUi9EvLzF0KwTc7p5iTU7p6BCzTxU5dYFqbEg6ed8rFuBYEj90NLZnzTN9YQnlf3zzBoZGbF6EtNBtEbZZ/VfBOridbbL3B9du3yib3fZudcm+wRdDe/dcI2u3S6Z/fQv9h/SSev9+6Q5iCVg23Xbtmq3D9Z7bTVwO91T7rdF98Q+H97TnZd5P9y9j49IevZGOM8y4TTKff1/bmnAxTc8ybVimVbinUqJG5iaYwrrnLFcRjv3mViEA1C1rybEaNk8Rk+WB4SMfMyMC2VVO4bYmphwneDkPi7MM//v8nL+rIE161rJDZCUqeVsjziUS64nENHVQK8NKPX1VHNw4JXKDvF4RUsiK8ePE0RAbhRWCLFMs68cDAnfAY+wfN9gQNUd9aUFznj+NZdB/IMzS8dz8aDgbRA/j52csX4e8Xj8InF7+FV8UiHNxtotPVgkTv/rb7EzxLFNj6mPbG6YGOxumaALZazvDkx2gQDSP0J+zXS4lPAvMiZElScKU03fWh2OaR4gHXPrqlWcVSmCA1sj5QjxwRJWnR8YQUyzRluTI5GxiSDH4S+UP4CTElPB8G5j4sEsxi2fj9GJIqT01wDCPbOU8iVIDKXGypbzEeaP5BRBG2ub2iTGqYe8ILKUJbFxtqapRzvlQ8XXFzItOGDbtaYFBR5LWbbzgI8KtsHORSpnohhwHYiH5viKnSIodPeOY+/E7kaCGg65fcCiByCCCA7Az0L+MhXMOZrmZkfcD9P4YnP76PBu+j4fto+A7elx/6Fl46b8LzaEZQ0/k2qLaH/Xzx4omX1NNAtolqs41FoGt401KPYPKmkMTKBpboQ+SSGfbsRdCuHxt99loXeDcB7cPbojKXlnBlDhQ8PodJlSWpfxFan8b9d2+NVhuh7XVskuq21t4wYssZrS4PknYL2mb6hmtoomBhK7hLvLWZVmGsidA90m6i3MTNdZpAVuZaVKhR8+JJLRIUNzWHqaqPCeLhJt/zcusjEij0ABg6+MgVnuC+ZVDwsKi8bC7hbEr0teL78O55KbtJ0LfoFiaeFzJbm3+Mi77hR7JZtf0/9uHRxdNnL6Be8azMe/1j/AWZs/V9crBthI0MNYqyHHTCrzNvdCPjT87KfOin6ICYVIUqt7c+uUXrjmnYJtfw8OEN09nkEt2mKxtiz/nYfO5KGF/KDCswSZa0fjNRw2730k7TrQPKVhOwZRQ5GPvgnws93wEqJV05m+oU4KszLMbk2VQsyNowIt9u045q2vS2oeZwA0ngNUFWmuo9m8880o3B+kFNuu57tlFnztgrOOEEqx8Zx60tVWJPtE6bkR0I59ZJ6j1qWZf31Qg64+O3X7AM/5oA42M7zNw6DTeCst3VtL//HrQFq+HWD6KqeZ0TRteQXaaxvRpZm2TW5lOY61bSTE0Jwz172QMNC/JyskxdkTSyLKqpgTWREdQVW2+TU0iCqMVNFohSc0Q5MhjQn4ahPn+Gsqj43v8dAIifLPU4swAA
CLOUDINIT
  sync
  log "NoCloud seed written: instance-id $NODE_NAME-$SPEC_HASH"
}

stage_disks() {
  cat > /usr/local/sbin/prepare-data-disks.sh <<'DISKSETUP'
#!/usr/bin/env bash
# Option A data-disk preparation, mirroring the Ansible prepare_k8s_nodes role:
#   LVM on the data disks -> temporary mounts -> move /var and /var/lib ->
#   rewrite fstab by UUID -> the guest is rebooted by vCD afterwards.
#
# The script never reboots: it runs during the vCD post-customization phase and
# vCD power-cycles the guest once the phase returns. A marker on the root
# filesystem keeps it idempotent, and LVM/filesystem creation is skipped when
# it already exists.
set -euo pipefail

MARKER=/etc/vcd-data-disks.done
LOG=/root/vcd-data-disks.log
exec >>"$LOG" 2>&1

log() {
  echo "[$(date -Is)] $*"
}

if [[ -f "$MARKER" ]]; then
  log "data disks already prepared; nothing to do"
  exit 0
fi

for tool in pvcreate vgcreate lvcreate pvs vgs lvs mkfs blkid rsync blockdev mountpoint; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    log "missing required tool: $tool"
    exit 1
  fi
done

wait_for_device() {
  local dev="$1" size_gb="$2" i bytes expected
  expected=$((size_gb * 1024 * 1024 * 1024))
  for i in $(seq 1 60); do
    if [[ -b "$dev" ]]; then
      bytes=$(blockdev --getsize64 "$dev")
      # Allow 1 GiB tolerance for controller/geometry rounding.
      if (( bytes >= expected - 1073741824 && bytes <= expected + 1073741824 )); then
        return 0
      fi
      log "device $dev has unexpected size $bytes (expected about $expected)"
      return 1
    fi
    sleep 2
  done
  log "timed out waiting for $dev"
  return 1
}

prepare_disk() {
  local dev="$1" vg="$2" lv="$3" temp="$4" fs="$5" size_gb="$6"
  local lvdev existing_fs

  wait_for_device "$dev" "$size_gb"

  if pvs --noheadings -o pv_name "$dev" 2>/dev/null | grep -qw "$dev"; then
    log "$dev is already an LVM physical volume"
  else
    # Never overwrite a disk that already carries a filesystem or partition
    # table. A blank data disk has no signature.
    if blkid -p "$dev" >/dev/null 2>&1; then
      log "$dev already has a filesystem/partition signature; refusing to overwrite"
      return 1
    fi
    log "creating physical volume on $dev"
    pvcreate -ff -y "$dev"
  fi

  if ! vgs "$vg" >/dev/null 2>&1; then
    log "creating volume group $vg"
    vgcreate "$vg" "$dev"
  fi

  if ! lvs "$vg/$lv" >/dev/null 2>&1; then
    log "creating logical volume $vg/$lv"
    lvcreate -l 100%FREE -n "$lv" "$vg"
  fi

  lvdev=$(readlink -f "/dev/${vg}/${lv}")
  existing_fs=$(blkid -p -s TYPE -o value "$lvdev" 2>/dev/null || true)
  if [[ -n "$existing_fs" && "$existing_fs" != "$fs" ]]; then
    log "$lvdev already contains filesystem $existing_fs, expected $fs; refusing to format"
    return 1
  fi
  if [[ -z "$existing_fs" ]]; then
    log "formatting $lvdev as $fs"
    mkfs -t "$fs" "$lvdev"
  fi

  mkdir -p "$temp"
  if ! mountpoint -q "$temp"; then
    log "mounting $lvdev at $temp"
    mount "$lvdev" "$temp"
  fi
}

sync_data() {
  local src="$1" dst="$2"
  shift 2
  local excludes=() e

  if [[ ! -d "$src" ]]; then
    log "source $src does not exist; skipping copy"
    return 0
  fi
  # Skip only when the target volume already carries the data. The source being
  # a mount point is not enough: on a controller-made worker /var or /var/lib
  # can be mounted when this runs, and skipping there left the new volume empty
  # (no /var/lib/dpkg, apt then failed with "Unable to acquire the dpkg frontend
  # lock").
  if [[ -n "$(ls -A "$dst" 2>/dev/null | grep -v '^lost+found$')" ]]; then
    log "$dst already contains data; skipping copy of $src"
    return 0
  fi
  if [[ -z "$(ls -A "$src" 2>/dev/null)" ]]; then
    log "source $src is empty; skipping copy"
    return 0
  fi

  for e in "$@"; do
    excludes+=("--exclude=$e")
  done
  log "copying $src -> $dst (excludes: ${*:-none})"
  rsync -aHAX --one-file-system "${excludes[@]}" "$src"/ "$dst"/

  # Keep excluded child mount points present under the parent so the later
  # nested mount (e.g. /var/lib on data2) has a directory to mount over.
  for e in "$@"; do
    mkdir -p "$dst$e"
  done
}

write_fstab() {
  local final="$1" temp="$2" vg="$3" lv="$4" fs="$5"
  local lvdev uuid

  lvdev=$(readlink -f "/dev/${vg}/${lv}")
  uuid=$(blkid -s UUID -o value "$lvdev")
  if [[ -z "$uuid" ]]; then
    log "no UUID found on $lvdev"
    return 1
  fi

  # Remove stale entries for the temporary and final mount points, but keep
  # comments. The trailing whitespace in the pattern prevents /var from
  # matching /var/lib.
  sed -i "\#^[^#].*[[:space:]]${temp}[[:space:]]#d" /etc/fstab
  sed -i "\#^[^#].*[[:space:]]${final}[[:space:]]#d" /etc/fstab
  echo "UUID=$uuid $final $fs defaults 0 2" >>/etc/fstab
  log "fstab entry: UUID=$uuid $final $fs"
}
prepare_disk "/dev/sdb" "data1_vg" "data1_lv" "/data1" "ext4" 10
sync_data "/var" "/data1" "/lib"
write_fstab "/var" "/data1" "data1_vg" "data1_lv" "ext4"
prepare_disk "/dev/sdc" "data2_vg" "data2_lv" "/data2" "ext4" 30
sync_data "/var/lib" "/data2"
write_fstab "/var/lib" "/data2" "data2_vg" "data2_lv" "ext4"

touch "$MARKER"
sync
log "data disks prepared; vCD reboots the guest after post-customization so the new mounts take effect"
exit 0

DISKSETUP
  chmod 0700 /usr/local/sbin/prepare-data-disks.sh
  log "preparing data disks"
  /usr/local/sbin/prepare-data-disks.sh
}

stage_epoch() {
  # Belt and braces: the instance-id already differs from whatever the OVF
  # datasource recorded at first boot (it carries the spec hash), so cloud-init
  # runs the seed on the next boot even without this. Keeping the wipe means a
  # VM re-created from the same spec also converges.
  if cloud-init clean; then
    log "cloud-init state reset"
  else
    log "cloud-init clean failed (the instance-id still differs)"
  fi
}

log "stage plan for phase $PHASE"
case "$PHASE" in
  preCustomization|precustomization)
    # Only the network and the seed. Both need no egress and cannot block.
    run_stage net  stage_net
    run_stage seed stage_seed
    ;;
  postCustomization|postcustomization)
    # The seed is re-checked here so a VM whose pre phase was skipped still
    # converges; epoch runs last, immediately before vCD's reboot.
    run_stage seed  stage_seed
    run_stage disks stage_disks
    run_stage epoch stage_epoch
    ;;
  *)
    log "unknown phase '$PHASE': running the post-customization stages"
    run_stage seed  stage_seed
    run_stage disks stage_disks
    run_stage epoch stage_epoch
    ;;
esac

log "initscript finished phase=$PHASE; vCD owns the reboot"
exit 0
