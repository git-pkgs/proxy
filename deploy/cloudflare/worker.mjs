import documents from "./build/documents.json" with {type: "json"};
import {serve} from "./serve.mjs";

export default {
  fetch(request, env) {
    return serve(request, env.NATIVE_ORIGIN, documents);
  }
};
