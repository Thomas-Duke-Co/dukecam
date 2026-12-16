# DukeCam — TestFlight release runbook

Mirrors the PropertyOS pipeline. Bead `claudecode-hrjgg`.

Passwords and the App Store Connect API key are kept out of this public repo. Set
`ASC_KEY_ID` and `ASC_ISSUER_ID` in your shell before step 6.

| Fact | Value |
|------|-------|
| Bundle id | `com.thomasduke.dukecam` (ASC bundleId resource `7D5RXST65Q`) |
| Team | `6GJ6QQ9HWZ` (Thomas Duke Co) |
| Dist cert | `AQ93UQAS4S` "Apple Distribution: Trevor Duke (6GJ6QQ9HWZ)" (exp 2027-05-28), p12 `~/.config/apple/propertyos-dist.p12` (password kept privately) |
| Provisioning profile | `DukeCam App Store` (IOS_APP_STORE, ASC id `ZH4GPWPWRR`, uuid `cc5d1a49-aeb3-4711-9bd3-ca89858e086b`) |
| ASC API key | `$ASC_KEY_ID` / issuer `$ASC_ISSUER_ID` (kept privately), `.p8` in `~/.config/apple/` + `~/.appstoreconnect/private_keys/` |
| ASC app id | **create in web first** (API forbids `apps` CREATE) |

> ⚠️ `xcode-select` is on CommandLineTools → prefix every `xcodebuild`/`xcrun` with
> `export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer`.

## One-time: ASC app record (web only)
appstoreconnect.com → Apps → ＋ → New App → iOS, name **DukeCam** (or a free variant),
English (U.S.), bundle **com.thomasduke.dukecam**, SKU `dukecam-ios-001`, Full Access.
(TestFlight *internal* testing needs nothing else — no screenshots/description, no App
Review, so no Guideline 3.2 issue. Public/unlisted listing is a later, separate step —
see `reference_apple_unlisted_distribution`.)

## Cut a build
1. Bump `CFBundleVersion` in `DukeCam/Resources/Info.plist` (it's `$(CURRENT_PROJECT_VERSION)`;
   set `CURRENT_PROJECT_VERSION` in project.yml or pass literally — build 1 shipped as 1).
2. Temp keychain (prompt-free codesign): create `/tmp/dukecam-ci.keychain-db` with a throwaway password,
   import the p12, `set-key-partition-list`, add to `list-keychains`.
3. `xcodegen generate`
4. Archive (manual sign):
   ```
   xcodebuild -project DukeCam.xcodeproj -scheme DukeCam -sdk iphoneos \
     -destination 'generic/platform=iOS' -configuration Release \
     -archivePath build/DukeCam.xcarchive \
     CODE_SIGN_STYLE=Manual CODE_SIGN_IDENTITY="Apple Distribution: Trevor Duke (6GJ6QQ9HWZ)" \
     PROVISIONING_PROFILE_SPECIFIER="DukeCam App Store" DEVELOPMENT_TEAM=6GJ6QQ9HWZ archive
   ```
5. Export: `xcodebuild -exportArchive -archivePath build/DukeCam.xcarchive -exportPath build/export -exportOptionsPlist ExportOptions.plist`
6. Upload: `xcrun altool --upload-app -f build/export/DukeCam.ipa -t ios --apiKey "$ASC_KEY_ID" --apiIssuer "$ASC_ISSUER_ID"`
7. Wait for processing (VALID), then attach to the internal TestFlight group:
   `~/bin/asc post betaGroups/<groupId>/relationships/builds '{"data":[{"type":"builds","id":"<buildId>"}]}'`
   (create an internal group once via web or `asc post betaGroups`).
