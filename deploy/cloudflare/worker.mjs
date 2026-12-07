import {forward, nativeRequest} from "./origin.mjs";

export default {
  fetch(request, env) {
    return forward(nativeRequest(request, env.NATIVE_ORIGIN));
  }
};
