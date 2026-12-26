class SyntheticLogin {
browserSignInListeners=new Set;
openSignIn(e,t){const n="https://example.invalid/login";console.log(`[engine] opening browser ${t} uuid=${e.uuid}`),this.openUrl(n),this.publish();}
}
